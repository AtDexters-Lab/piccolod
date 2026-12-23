package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"piccolod/internal/api"
	"piccolod/internal/app"
	"piccolod/internal/app/catalog"
	authpkg "piccolod/internal/auth"
	"piccolod/internal/autounlock"
	"piccolod/internal/cluster"
	"piccolod/internal/consensus"
	"piccolod/internal/container"
	crypt "piccolod/internal/crypt"
	pki "piccolod/internal/crypto"
	"piccolod/internal/events"
	"piccolod/internal/firewall"
	"piccolod/internal/health"
	hostnamepkg "piccolod/internal/hostname"
	"piccolod/internal/identity"
	"piccolod/internal/lifecycle"
	"piccolod/internal/mdns"
	"piccolod/internal/network"
	"piccolod/internal/network/nmclient"
	stunpkg "piccolod/internal/network/stun"
	"piccolod/internal/oidc"
	"piccolod/internal/onboarding"
	"piccolod/internal/pcv"
	"piccolod/internal/persistence"
	"piccolod/internal/provisioning"
	"piccolod/internal/remote"
	"piccolod/internal/remote/nexusclient"
	"piccolod/internal/resources/pressure"
	"piccolod/internal/router"
	"piccolod/internal/runner"
	"piccolod/internal/runtime/commands"
	"piccolod/internal/runtime/supervisor"
	"piccolod/internal/services"
	"piccolod/internal/services/middleware"
	l7oidc "piccolod/internal/services/middleware/l7/oidc"
	"piccolod/internal/state/paths"
	"piccolod/internal/storage"
	"piccolod/internal/storage/diskprep"
	"piccolod/internal/storage/drbd"
	"piccolod/internal/storage/nbd"
	"piccolod/internal/storage/poolguard"
	"piccolod/internal/sysconfig/timezone"
	"piccolod/internal/terminal"
	"piccolod/internal/tpm"
	"piccolod/internal/tunnelauth"
	"piccolod/internal/update"

	"github.com/coreos/go-systemd/v22/daemon"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"

	webassets "piccolod"
)

const (
	acmeHTTPFallbackPort    = services.ACMEHTTPFallbackPort
	maxStaticAssetPathLen   = 4 * 1024 // guard against path-based DoS
	shutdownPreDrainTimeout = 60 * time.Second
	shutdownAppDrainTimeout = 60 * time.Second
)

var errInvalidStaticPath = errors.New("invalid static asset path")

type unlockReloader interface {
	ReloadFromStorage() error
}

type osUpdateManager interface {
	Status(context.Context) (update.Status, error)
	SnapshotState(context.Context) (update.SnapshotState, error)
	Apply(context.Context) error
	Rollback(context.Context, string) error
	Reboot(context.Context) error
	ForceReboot(context.Context) error
	PowerOff(context.Context) error
	Watch(context.Context) error
}

type recoveryUpdateManager interface {
	RunInitialRecovery(context.Context)
	WatchAfterInitial(context.Context) error
}

// GinServer holds all the core components for our application using Gin framework.
type GinServer struct {
	appManager     *app.AppManager
	serviceManager *services.ServiceManager
	persistence    persistence.Service
	authRepo       persistence.AuthRepo
	mdnsManager    *mdns.Manager
	remoteManager  *remote.Manager
	router         *gin.Engine
	version        string
	events         *events.Bus
	// decryptedEvents is the lifecycle-filtered view consumed by app/catalog
	// owners. Raw persistence unlock events never enter this bus.
	decryptedEvents *events.Bus
	progress        *events.BusProgressReporter
	leadership      *cluster.Registry
	supervisor      *supervisor.Supervisor
	dispatcher      *commands.Dispatcher
	routeManager    *router.Manager
	tlsMux          *services.TlsMux
	tunnelAuth      *tunnelauth.Service
	remoteResolver  *serviceRemoteResolver
	httpSrv         *http.Server
	unlockReady     chan struct{}
	unlockReadyOnce sync.Once

	secureSrv      *http.Server
	secureListener net.Listener
	// securePort is read by the observeRemoteConfig subscriber goroutine via
	// resolvePortalPort(); written by initSecureLoopback / stopSecureLoopback.
	// atomic.Int32 documents the cross-goroutine intent and silences the race
	// detector. The fallback path in resolvePortalPort already tolerates a
	// transient zero load (PORT env / 80), so functional behavior is unchanged.
	securePort atomic.Int32

	// Precomputed ETags and cache policies for embedded web assets
	staticCache *staticAssetCache

	// Optional OpenAPI request validation (Phase 0)
	apiValidator *openAPIValidator

	// Auth & sessions (Phase 1)
	authManager *authpkg.Manager
	sessions    *authpkg.SessionStore
	userManager *authpkg.UserManager
	webauthnMgr *authpkg.WebAuthnManager
	inviteMgr   *authpkg.InviteManager
	// simple rate-limit counters for login failures
	loginFailures int
	resetFailures int
	// per-IP rate limiter for public passkey/invite endpoints
	passkeyRateLimiter *ipRateLimiter
	// per-username rate limiter for password login (D-12)
	loginRateLimiter *loginRateLimiter

	// Serializes concurrent /crypto/setup requests to prevent parallel LUKS init.
	setupMu sync.Mutex

	// Crypto manager for lock/unlock of app data volumes
	cryptoManager      *crypt.Manager
	storageMgr         *storage.Manager
	pcvPublisher       *pcv.Publisher
	pcvImporter        *pcv.Importer
	healthTracker      *health.Tracker
	taskGuard          *pressure.TaskGuard
	taskCriticalCommit func(pressure.TaskSnapshot) bool
	taskCensus         chan<- pressure.TaskCensus
	taskRecoveryStart  func(context.Context, *GinServer)
	taskGuardDisabled  bool
	childCapacity      childRequestCapacity
	updateManager      osUpdateManager
	catalogManager     *catalog.Manager

	// Keyslot reconciler — drains slot-1 (admin password) and slot-2
	// (recovery mnemonic) passphrase blobs across all v3 LUKS volumes
	// asynchronously after the synchronous handlers return (RFC 20260510).
	// nil when persistence is not LUKS-backed (test stubs); handlers fall
	// back to the legacy synchronous ProvisionLUKSKeyslot in that case.
	keyslotReconciler *persistence.KeyslotReconciler

	// Auto-unlock framework (opt-in per-device). Owns the pre-shutdown
	// ceremony, post-boot pickup goroutine, Test action, and Update. nil
	// before NewGinServer wires it (or if construction failed — feature is
	// opt-in, server still boots).
	autounlockOrch *autounlock.Orchestrator
	// autounlockScheduler runs the maintenance-window auto-reboot tick.
	// nil when the orchestrator construction failed.
	autounlockScheduler *autounlock.Scheduler
	// autounlockPickupCancel cancels the pickup goroutine's context. Stop's
	// Phase 0 calls this BEFORE invoking RunCeremony so a slow pickup (e.g.,
	// mid-namek-HTTP) returns promptly and releases the orchestrator mutex.
	autounlockPickupCancel context.CancelFunc

	// Automatic pickup and manual unlock share this one process-local complete-
	// unlock owner. Main pre-registers the non-blocking fatal callback.
	unlockExecutionMu      sync.Mutex
	unlockExecution        *unlockExecutionCoordinator
	unlockFatalRecovery    func()
	decryptedOwnersStarted atomic.Bool

	// timezoneMgr wraps timedatectl set-timezone + /etc/localtime readback.
	// Used by the X-Browser-Timezone middleware (one-shot capture from the
	// browser's IANA hint), the Settings → System → Timezone HTTP endpoints,
	// and the auto-unlock scheduler's pre-fire safety gate.
	timezoneMgr *timezone.Manager

	// OIDC Provider (cached)
	oidcProvider   *oidc.Provider
	oidcProviderMu sync.Mutex

	// Internal CA for OIDC Back-Channel
	internalCA   *pki.InternalCA
	internalCAMu sync.Mutex
	internalSrv  *http.Server

	// Cached TLS certificate for GetCertificate callback (avoids disk I/O per handshake)
	cachedCert   *tls.Certificate
	cachedCertMu sync.RWMutex

	// Cert SAN refresh subscription cleanup
	certRefreshUnsub func()

	reloadersMu     sync.RWMutex
	unlockReloaders []unlockReloader

	// Onboarding and Install to Disk
	onboardingMgr     *onboarding.Manager
	installer         *onboarding.Installer
	execRunner        runner.CommandRunner
	provisioningState *provisioning.State

	// Composite system-readiness state. Single source of truth for "is the
	// post-unlock plane ready?" — closes the race window where SDEK was
	// loaded but persistence was still loading. See internal/lifecycle.
	lifecycle *lifecycle.Coordinator

	// Persistent terminal sessions
	terminalManager *terminal.Manager

	// Network manager (WiFi uplink + watchdog)
	networkManager    *network.Manager
	networkSupervisor *network.Supervisor

	// Namek identity service (RFC 20260312)
	identityService *identity.Service
	stunService     *stunpkg.Service
	tpmMu           sync.Mutex // protects tpmResult (written by recovery goroutine, read by Stop)
	tpmResult       *tpm.OpenResult
	certProvider    *remote.FileCertProvider

	// Namek adapter lifecycle (owned by gin_server, not remote.Manager)
	namekAdapter       nexusclient.Adapter
	namekAdapterCancel context.CancelFunc
	namekLastKey       string
	namekStopped       atomic.Bool
	namekMu            sync.RWMutex // protects namek adapter fields + namek domain state
	namekACME          *identity.NamekACMEClient
	namekDomainClient  *identity.NamekDomainClient  // domain management client
	namekDomains       map[string]*namekDomainState // alias hostname → namek state
	namekReconcileStop context.CancelFunc           // cancels in-flight reconciliation

	// Event bus subscription cleanup (SubscribeWithCancel cancels)
	busUnsubs []func()

	// Operation context for state-mutating handlers. Derived from Background(),
	// canceled at the start of Stop(). Decouples mutations from HTTP request
	// lifetime while remaining visible to graceful shutdown.
	opCtx    context.Context
	opCancel context.CancelFunc

	// Reconstructible golden/rootfs maintenance has one post-Ready worker.
	// Nudges coalesce; every pass is finite and retries from completion while
	// the server remains unlocked.
	rootfsMaintenanceMu             sync.Mutex
	rootfsMaintenanceCancel         context.CancelFunc
	rootfsMaintenanceDone           chan struct{}
	rootfsMaintenanceNudge          chan struct{}
	rootfsMaintenanceRetryInterval  time.Duration
	rootfsMaintenanceAttemptTimeout time.Duration
	rootfsMaintenancePass           func(context.Context) error

	// Task-pressure recovery reconciliation is an optional mutating owner. Stop
	// closes admission before DRAIN, cancels any in-flight pass through opCtx,
	// and waits for it before app quiescence begins.
	taskResumeMu        sync.Mutex
	taskResumeWG        sync.WaitGroup
	taskResumeAccepting bool
	taskResumeQueued    bool

	// The process-level recovery controller owns ordering and retry policy. The
	// server owns only capability execution and makes app steady-state startup
	// idempotent while per-app startup attempts remain explicitly serialized.
	taskRecoveryAppsMu          sync.Mutex
	taskRecoveryPendingApps     map[string]struct{}
	taskRecoveryPressureMu      sync.RWMutex
	taskRecoveryGlobalPressure  *events.ResourcePressureEvent
	taskRecoveryAppSteadyOnce   sync.Once
	taskRecoveryUpdateWatchOnce sync.Once
	taskRecoverySchedulerOnce   sync.Once
}

// acceptReadyListener closes accepting immediately before the HTTP server
// enters its first kernel Accept. Binding alone is not sufficient readiness
// proof for Piccolod because this listener is the appliance's only access
// plane.
type acceptReadyListener struct {
	net.Listener
	once      sync.Once
	accepting chan struct{}
}

func newAcceptReadyListener(listener net.Listener) *acceptReadyListener {
	return &acceptReadyListener{Listener: listener, accepting: make(chan struct{})}
}

func (l *acceptReadyListener) Accept() (net.Conn, error) {
	l.once.Do(func() { close(l.accepting) })
	return l.Listener.Accept()
}

// serverContext returns the server-scoped operation context, falling back to
// context.Background() for test server instances that skip NewGinServer.
func (s *GinServer) serverContext() context.Context {
	if s.opCtx != nil {
		return s.opCtx
	}
	return context.Background()
}

func (s *GinServer) queueTaskPressureResume(reconcile func(context.Context)) {
	if reconcile == nil {
		return
	}
	s.taskResumeMu.Lock()
	ctx := s.serverContext()
	if !s.taskResumeAccepting || s.taskResumeQueued || ctx.Err() != nil {
		s.taskResumeMu.Unlock()
		return
	}
	s.taskResumeQueued = true
	s.taskResumeWG.Add(1)
	s.taskResumeMu.Unlock()

	go func() {
		defer func() {
			s.taskResumeMu.Lock()
			s.taskResumeQueued = false
			s.taskResumeMu.Unlock()
			s.taskResumeWG.Done()
		}()
		reconcile(ctx)
	}()
}

func (s *GinServer) stopTaskPressureResumeAdmission() {
	s.taskResumeMu.Lock()
	s.taskResumeAccepting = false
	s.taskResumeMu.Unlock()
}

func (s *GinServer) waitTaskPressureResume(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	go func() {
		s.taskResumeWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("join task-pressure reconciliation: %w", ctx.Err())
	}
}

func joinShutdownOwners(ctx context.Context, joins ...func(context.Context) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	results := make(chan error, len(joins))
	for _, join := range joins {
		join := join
		go func() {
			results <- join(ctx)
		}()
	}

	var errs []error
	for range joins {
		select {
		case err := <-results:
			if err != nil {
				errs = append(errs, err)
			}
		case <-ctx.Done():
			return errors.Join(append(errs, ctx.Err())...)
		}
	}
	return errors.Join(errs...)
}

func shutdownHTTPServers(ctx context.Context, servers ...*http.Server) error {
	joins := make([]func(context.Context) error, 0, len(servers))
	for _, server := range servers {
		if server == nil {
			continue
		}
		server := server
		joins = append(joins, func(ctx context.Context) error {
			if err := server.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})
	}
	return joinShutdownOwners(ctx, joins...)
}

// opContext returns a context for state-mutating operations that survives HTTP
// disconnections but respects server shutdown. Callers must defer the cancel func.
func (s *GinServer) opContext(c *gin.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(s.serverContext(), timeout)
	ctx = app.WithLifecycleAdmissionContext(ctx, c.Request.Context())
	if taskID := c.GetHeader("X-Piccolo-Task-ID"); taskID != "" {
		ctx = app.WithTaskID(ctx, taskID)
	}
	return ctx, cancel
}

type secureContextKey struct{}

var secureContextKeyInstance = secureContextKey{}

// relayClientIPKey stores the real client IP from Nexus-relayed connections
// in the request context. Set by the secure loopback's ConnContext hook.
type relayClientIPKey struct{}

var relayClientIPKeyInstance = relayClientIPKey{}

// Retry budget constants moved to middleware/hint.go (HintRetryAttempts /
// HintRetryInterval) so the secure-loopback ConnContext hook and the L4
// chain entry share one source of truth on the registration race window.

// portUnpublisherFunc adapts a function into services.PortUnpublisher.
type portUnpublisherFunc func(int)

func (f portUnpublisherFunc) Unpublish(p int) { f(p) }

// portPublisherFunc adapts a function into services.PortPublisher.
type portPublisherFunc func(int)

func (f portPublisherFunc) Publish(p int) { f(p) }

// remoteBase represents a single remote hostname base for resolution.
// The resolver maintains a unified list, source-tagged for independent management.
type remoteBase struct {
	source     string // source identifier for targeted removal
	portalHost string // e.g., "portal.home.example.com" or "slug.test.local"
	domain     string // base domain for app subdomain matching
}

type serviceRemoteResolver struct {
	services    *services.ServiceManager
	mu          sync.RWMutex
	aliases     map[string]string // hostname → DerivedHostLabel (or nexusclient.PortalHostLabel)
	port        int
	tlsMuxPort  int
	remoteBases []remoteBase // unified list of all remote bases (RFC 20260312)
}

func newServiceRemoteResolver(svc *services.ServiceManager) *serviceRemoteResolver {
	port := 80
	if p := os.Getenv("PORT"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 {
			port = v
		}
	}
	return &serviceRemoteResolver{services: svc, port: port}
}

// UpdateAliases sets the alias hostname→hostLabel mapping for routing.
// hostLabel is a DerivedHostLabel or PortalHostLabel for portal-targeted aliases.
func (r *serviceRemoteResolver) UpdateAliases(aliases map[string]string) {
	r.mu.Lock()
	r.aliases = aliases
	r.mu.Unlock()
}

// AliasHostLabels returns a snapshot of the current alias hostname→hostLabel map.
// Safe for concurrent use: UpdateAliases replaces the entire map atomically,
// so the returned reference remains immutable after this call.
func (r *serviceRemoteResolver) AliasHostLabels() map[string]string {
	r.mu.RLock()
	aliases := r.aliases
	r.mu.RUnlock()
	return aliases
}

// SetRemoteBases replaces all remote bases for a given source, preserving entries from other sources.
// Self-hosted bases are kept first so PortalHosts()[0] is the user-configured domain when
// both sources are active. Resolution correctness does not depend on ordering — Resolve and
// PortalHostForRequest use two-pass specificity matching (exact portal first, then subdomain).
func (r *serviceRemoteResolver) SetRemoteBases(source string, bases []remoteBase) {
	r.mu.Lock()
	var kept []remoteBase
	for _, b := range r.remoteBases {
		if b.source != source {
			kept = append(kept, b)
		}
	}
	// Self-hosted first for stable PortalHosts()[0] ordering.
	if source == "self-hosted" {
		r.remoteBases = append(bases, kept...)
	} else {
		r.remoteBases = append(kept, bases...)
	}
	r.mu.Unlock()
}

func (r *serviceRemoteResolver) IsRemoteHostname(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" {
		return false
	}
	r.mu.RLock()
	aliases := r.aliases
	bases := r.remoteBases
	r.mu.RUnlock()

	for _, rb := range bases {
		if host == rb.portalHost {
			return true
		}
		if rb.domain != "" && strings.HasSuffix(host, "."+rb.domain) {
			return true
		}
	}
	if _, ok := aliases[host]; ok {
		return true
	}
	return false
}

func (r *serviceRemoteResolver) SetTlsMuxPort(p int) { r.mu.Lock(); r.tlsMuxPort = p; r.mu.Unlock() }

// PortalHostForRequest returns the portal hostname that the given request host belongs to.
// For "app.slug.test.local" it returns "slug.test.local"; for "portal.example.com" it returns
// "portal.example.com". Returns "" if the host is not a recognized remote hostname.
// Only considers active portals (those registered via SetRemoteBases).
// Exact portal matches are checked before suffix (subdomain) matches to avoid
// misclassifying a more-specific portal as a subdomain of a less-specific one
// (e.g., slug.example.com should not match the example.com base).
func (r *serviceRemoteResolver) PortalHostForRequest(host string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" {
		return ""
	}
	r.mu.RLock()
	aliases := r.aliases
	bases := r.remoteBases
	r.mu.RUnlock()

	// Pass 1: exact portal match (highest specificity).
	for _, rb := range bases {
		if rb.portalHost != "" && host == rb.portalHost {
			return rb.portalHost
		}
	}
	// Pass 2: subdomain match (longest domain wins to handle nested bases correctly).
	var bestHost string
	var bestLen int
	for _, rb := range bases {
		if rb.portalHost != "" && rb.domain != "" && strings.HasSuffix(host, "."+rb.domain) {
			if len(rb.domain) > bestLen {
				bestHost = rb.portalHost
				bestLen = len(rb.domain)
			}
		}
	}
	if bestHost != "" {
		return bestHost
	}
	// Alias domains are registered alongside the self-hosted portal config.
	// Map them to the first available portal host (aliases are self-hosted only today).
	if _, ok := aliases[host]; ok && len(bases) > 0 {
		for _, rb := range bases {
			if rb.portalHost != "" {
				return rb.portalHost
			}
		}
	}
	return ""
}

// PortalHosts returns all distinct active portal hostnames from remote bases.
// Only includes portals whose source is currently active (set via SetRemoteBases).
func (r *serviceRemoteResolver) PortalHosts() []string {
	r.mu.RLock()
	bases := r.remoteBases
	r.mu.RUnlock()

	seen := make(map[string]struct{})
	var hosts []string
	for _, rb := range bases {
		if rb.portalHost != "" {
			if _, ok := seen[rb.portalHost]; !ok {
				seen[rb.portalHost] = struct{}{}
				hosts = append(hosts, rb.portalHost)
			}
		}
	}
	return hosts
}

func (r *serviceRemoteResolver) RecordConnectionHint(localPort, sourcePort, remotePort int, isTLS bool, clientIP string) {
	if r.services == nil || sourcePort <= 0 {
		return
	}
	// Skip cleartext portal requests (HTTP→HTTPS redirects, ACME HTTP-01 probes).
	// These have no hint consumer and would leak into the map.
	// TLS portal requests flow through the TLS mux → secure loopback ConnContext.
	if localPort == r.port && !isTLS {
		return
	}
	r.services.RegisterProxyHint(localPort, sourcePort, remotePort, isTLS, clientIP)
}

func (r *serviceRemoteResolver) Resolve(hostname string, remotePort int, isTLS bool) (int, bool) {
	res := r.ResolveRoute(hostname, remotePort, isTLS)
	if res.Decision == nexusclient.RouteAllow {
		return res.Port, true
	}
	return 0, false
}

func (r *serviceRemoteResolver) ResolveRoute(hostname string, remotePort int, isTLS bool) nexusclient.RouteResolution {
	h := strings.TrimSuffix(strings.ToLower(hostname), ".")
	r.mu.RLock()
	aliases := r.aliases
	portalPort := r.port
	tlsMuxPort := r.tlsMuxPort
	bases := r.remoteBases
	r.mu.RUnlock()

	normPort := remotePort
	if normPort == acmeHTTPFallbackPort {
		normPort = 80
	}

	// Check aliases first — they carry per-hostname routing (hostLabel).
	if aliases != nil {
		res := r.resolveAlias(h, aliases, portalPort, tlsMuxPort, normPort, isTLS)
		if res.Decision != nexusclient.RouteNoMatch {
			return res
		}
	}

	// Resolve against all remote bases. Use two passes to ensure exact portal
	// matches take priority over subdomain matches (avoids misrouting when one
	// portal hostname is a subdomain of another's domain).
	// Pass 1: exact portal match only.
	for _, rb := range bases {
		if rb.portalHost != "" && h == rb.portalHost {
			res := r.resolveAgainstBase(h, rb.portalHost, rb.domain, portalPort, tlsMuxPort, normPort, isTLS)
			if res.Decision != nexusclient.RouteNoMatch {
				return res
			}
		}
	}
	// Pass 2: subdomain matches (longest domain wins — consistent with PortalHostForRequest).
	var bestBase *remoteBase
	var bestLen int
	for i := range bases {
		rb := &bases[i]
		if rb.portalHost == "" || h == rb.portalHost {
			continue // already checked in pass 1
		}
		if rb.domain != "" && strings.HasSuffix(h, "."+rb.domain) && len(rb.domain) > bestLen {
			bestBase = rb
			bestLen = len(rb.domain)
		}
	}
	if bestBase != nil {
		res := r.resolveAgainstBase(h, bestBase.portalHost, bestBase.domain, portalPort, tlsMuxPort, normPort, isTLS)
		if res.Decision != nexusclient.RouteNoMatch {
			return res
		}
	}

	return nexusclient.RouteResolution{Decision: nexusclient.RouteNoMatch}
}

func (r *serviceRemoteResolver) ResolveTunnelTarget(hostname string, remotePort int) (services.ServiceEndpoint, bool) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostname)), ".")
	if h == "" {
		return services.ServiceEndpoint{}, false
	}
	if remotePort <= 0 {
		remotePort = 443
	}
	r.mu.RLock()
	aliases := r.aliases
	bases := r.remoteBases
	r.mu.RUnlock()

	if aliases != nil {
		if label, ok := aliases[h]; ok {
			return r.resolveTunnelTargetByLabel(label, remotePort)
		}
	}

	for _, rb := range bases {
		if rb.portalHost != "" && h == rb.portalHost {
			return services.ServiceEndpoint{}, false
		}
	}
	var bestDomain string
	var bestLen int
	for _, rb := range bases {
		if rb.portalHost == "" || h == rb.portalHost || rb.domain == "" {
			continue
		}
		if strings.HasSuffix(h, "."+rb.domain) && len(rb.domain) > bestLen {
			bestDomain = rb.domain
			bestLen = len(rb.domain)
		}
	}
	if bestDomain == "" {
		return services.ServiceEndpoint{}, false
	}
	label := h[:len(h)-len("."+bestDomain)]
	if idx := strings.Index(label, "."); idx != -1 {
		label = label[:idx]
	}
	return r.resolveTunnelTargetByLabel(label, remotePort)
}

func (r *serviceRemoteResolver) resolveTunnelTargetByLabel(label string, remotePort int) (services.ServiceEndpoint, bool) {
	if label == "" || label == nexusclient.PortalHostLabel || r.services == nil {
		return services.ServiceEndpoint{}, false
	}
	ep, ok := r.services.ResolveByHostLabel(label, remotePort)
	if !ok || !ep.RequiresTLSMuxAuth || ep.ConnectionAuth == nil || ep.ConnectionAuth.MTLS == nil {
		return services.ServiceEndpoint{}, false
	}
	if ep.ConnectionAuth.MTLS.Verifier.Type != "piccolo_session" {
		return services.ServiceEndpoint{}, false
	}
	return ep, true
}

// resolveAlias resolves a hostname against the alias map.
func (r *serviceRemoteResolver) resolveAlias(
	h string,
	aliases map[string]string,
	portalPort, tlsMuxPort, normPort int,
	isTLS bool,
) nexusclient.RouteResolution {
	hostLabel, ok := aliases[h]
	if !ok {
		return nexusclient.RouteResolution{Decision: nexusclient.RouteNoMatch}
	}
	if hostLabel == nexusclient.PortalHostLabel || hostLabel == "" {
		if normPort == 80 && portalPort > 0 {
			return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: portalPort}
		}
		if isTLS && tlsMuxPort > 0 {
			return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: tlsMuxPort}
		}
		return nexusclient.RouteResolution{Decision: nexusclient.RouteNoMatch}
	}
	if r.services != nil {
		if ep, found := r.services.ResolveByHostLabelAnyPort(hostLabel); found && routeHTTP01ToPortal(ep, normPort, portalPort, isTLS) {
			return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: portalPort}
		}
		if ep, found := r.services.ResolveByHostLabel(hostLabel, normPort); found {
			return routeEndpoint(ep, normPort, isTLS, tlsMuxPort)
		}
		if ep, found := r.services.ResolveByHostLabelAnyPort(hostLabel); found && ep.RequiresTLSMuxAuth {
			return nexusclient.RouteResolution{Decision: nexusclient.RouteDeny}
		}
	}
	return nexusclient.RouteResolution{Decision: nexusclient.RouteNoMatch}
}

// resolveAgainstBase resolves a hostname against a single portal+domain base.
func (r *serviceRemoteResolver) resolveAgainstBase(
	h, portal, domain string,
	portalPort, tlsMuxPort, normPort int,
	isTLS bool,
) nexusclient.RouteResolution {
	// Portal host (apex): route to portal port / TLS mux.
	if h == portal {
		if normPort == 80 && portalPort > 0 {
			return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: portalPort}
		}
		if isTLS && tlsMuxPort > 0 {
			return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: tlsMuxPort}
		}
		return nexusclient.RouteResolution{Decision: nexusclient.RouteNoMatch}
	}

	// Extract host label from <app>.<base> or <listener>-<app>.<base>
	if domain != "" {
		suffix := "." + domain
		if strings.HasSuffix(h, suffix) {
			label := h[:len(h)-len(suffix)]
			if idx := strings.Index(label, "."); idx != -1 {
				label = label[:idx]
			}
			if label != "" && r.services != nil {
				if ep, ok := r.services.ResolveByHostLabelAnyPort(label); ok && routeHTTP01ToPortal(ep, normPort, portalPort, isTLS) {
					return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: portalPort}
				}
				if ep, ok := r.services.ResolveByHostLabel(label, normPort); ok {
					return routeEndpoint(ep, normPort, isTLS, tlsMuxPort)
				}
				if ep, ok := r.services.ResolveByHostLabelAnyPort(label); ok && ep.RequiresTLSMuxAuth {
					return nexusclient.RouteResolution{Decision: nexusclient.RouteDeny}
				}
			}
		}
	}

	return nexusclient.RouteResolution{Decision: nexusclient.RouteNoMatch}
}

func routeHTTP01ToPortal(ep services.ServiceEndpoint, normPort, portalPort int, isTLS bool) bool {
	return !isTLS && normPort == 80 && portalPort > 0 && ep.Flow != api.FlowTLS
}

func routeEndpoint(ep services.ServiceEndpoint, normPort int, isTLS bool, tlsMuxPort int) nexusclient.RouteResolution {
	if ep.RequiresTLSMuxAuth {
		if isTLS && tlsMuxPort > 0 {
			return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: tlsMuxPort}
		}
		return nexusclient.RouteResolution{Decision: nexusclient.RouteDeny}
	}
	if ep.Flow == api.FlowTLS {
		return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: ep.PublicPort}
	}
	if isTLS && tlsMuxPort > 0 {
		return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: tlsMuxPort}
	}
	if normPort == 80 {
		return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: ep.PublicPort}
	}
	return nexusclient.RouteResolution{Decision: nexusclient.RouteAllow, Port: ep.PublicPort}
}

// remoteStatusAdapter adapts remote.Manager to services.RemoteStatusProvider.
// This bridges the remote manager to the services layer for health computation.
type remoteStatusAdapter struct {
	rm *remote.Manager
}

func (a *remoteStatusAdapter) GetRemoteStatus() services.RemoteStatus {
	if a.rm == nil {
		return services.RemoteStatus{}
	}
	st := a.rm.Status()
	return services.RemoteStatus{
		Enabled:        st.Enabled,
		Solver:         st.Solver,
		PortalHostname: st.PortalHostname,
	}
}

func (a *remoteStatusAdapter) GetCertificates() []services.RemoteCertificate {
	if a.rm == nil {
		return nil
	}
	certs := a.rm.ListCertificates()
	result := make([]services.RemoteCertificate, len(certs))
	for i, c := range certs {
		result[i] = services.RemoteCertificate{
			ID:            c.ID,
			Domains:       c.Domains,
			Status:        c.Status,
			FailureClass:  string(c.FailureClass),
			FailureCode:   c.FailureCode,
			FailureReason: c.FailureReason,
			RetryAt:       c.RetryAt,
			ExpiresAt:     c.ExpiresAt,
		}
	}
	return result
}

func (a *remoteStatusAdapter) GetAliases() []services.RemoteAlias {
	if a.rm == nil {
		return nil
	}
	aliases := a.rm.ListAliases()
	result := make([]services.RemoteAlias, len(aliases))
	for i, al := range aliases {
		result[i] = services.RemoteAlias{
			Hostname: al.Hostname,
			Listener: al.Listener,
		}
	}
	return result
}

// GinServerOption is a function that configures a GinServer.
type GinServerOption func(*GinServer)

// WithVersion sets the version for the server.
func WithGinVersion(version string) GinServerOption {
	return func(s *GinServer) {
		s.version = version
	}
}

// WithUpdateManager allows tests to inject a stub update manager.
func WithUpdateManager(m osUpdateManager) GinServerOption {
	return func(s *GinServer) {
		s.updateManager = m
	}
}

// WithTaskEmergencyOwner connects the constant-size task guard to the
// process-level first-wins fatal owner in cmd/piccolod. commitCritical must be
// synchronous and non-blocking.
func WithTaskEmergencyOwner(commitCritical func(pressure.TaskSnapshot) bool, census chan<- pressure.TaskCensus) GinServerOption {
	return func(s *GinServer) {
		s.taskCriticalCommit = commitCritical
		s.taskCensus = census
	}
}

// WithTaskRecoveryStart installs the cmd-owned recovery runner. In recovery
// mode Start invokes this callback after the sole access listener is accepting
// instead of entering the normal bulk optional-owner path. A non-nil callback
// is the sole recovery-mode authority.
func WithTaskRecoveryStart(start func(context.Context, *GinServer)) GinServerOption {
	return func(s *GinServer) {
		s.taskRecoveryStart = start
	}
}

// WithTaskGuardDisabled is an explicit development/test escape hatch for
// processes that do not run inside the finite production systemd cgroup.
// Production callers must leave the guard enabled and satisfy the image policy.
func WithTaskGuardDisabled(disabled bool) GinServerOption {
	return func(s *GinServer) {
		s.taskGuardDisabled = disabled
	}
}

// WithUnlockFatalRecovery registers the process-level owner signalled when the
// complete-unlock body exceeds its independent liveness bound. The callback
// owns marker advancement and bounded process exit; server code never exits.
func WithUnlockFatalRecovery(callback func()) GinServerOption {
	return func(s *GinServer) {
		s.unlockFatalRecovery = callback
	}
}

// NewGinServer creates the main server application using Gin and initializes all its components.
func NewGinServer(opts ...GinServerOption) (*GinServer, error) {
	// A missing or malformed task monitor must not prevent construction of the
	// appliance's sole access plane. The admission gate permits monitor-
	// unavailable child work only inside this synchronous core window; genuine
	// Warning and Critical pressure remain fenced.
	pressure.DefaultAdmission.BeginCoreStartup()
	defer pressure.DefaultAdmission.EndCoreStartup()

	preconfigured := &GinServer{}
	for _, opt := range opts {
		opt(preconfigured)
	}

	// Create Podman CLI for app management
	podmanCLI := &container.PodmanCLI{}

	// Initialize shared infrastructure
	eventsBus := events.NewBus()
	progressReporter := events.NewBusProgressReporter(eventsBus)
	leadershipReg := cluster.NewRegistry()
	sup := supervisor.New()
	dispatch := commands.NewDispatcher()
	consensusMgr := consensus.NewStub(leadershipReg, eventsBus)
	stateDir := paths.CoreRoot()
	cmgr, err := crypt.NewManager(stateDir)
	if err != nil {
		return nil, fmt.Errorf("crypto manager init: %w", err)
	}
	healthTracker := health.NewTracker()
	var serverRef atomic.Pointer[GinServer]
	taskGuard := pressure.NewTaskGuard(pressure.TaskGuardConfig{
		Disabled:       preconfigured.taskGuardDisabled,
		Admission:      pressure.DefaultAdmission,
		Health:         healthTracker,
		Bus:            eventsBus,
		CommitCritical: preconfigured.taskCriticalCommit,
		Census:         preconfigured.taskCensus,
		CloseDetached: func() {
			if srv := serverRef.Load(); srv != nil && srv.terminalManager != nil {
				srv.terminalManager.CloseDetached()
			}
		},
		OnNormal: func() {
			srv := serverRef.Load()
			if srv == nil || srv.appManager == nil {
				return
			}
			srv.queueTaskPressureResume(srv.appManager.ReconcileOnce)
		},
		SessionCount: func() int {
			if srv := serverRef.Load(); srv != nil && srv.terminalManager != nil {
				return srv.terminalManager.Count()
			}
			return 0
		},
		LifecycleOwner: pressure.CurrentLifecycleOwner,
	})
	// Sample synchronously before any constructor-owned child probe. The
	// supervisor reuses this already-running component and stops it last.
	taskGuard.SampleNow()
	if err := taskGuard.Start(context.Background()); err != nil {
		return nil, fmt.Errorf("start task guard: %w", err)
	}
	constructionComplete := false
	defer func() {
		if !constructionComplete {
			stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = taskGuard.Stop(stopCtx)
		}
	}()
	sup.Register(taskGuard)

	// Wire key material changed callback to emit control store commit event.
	// This signals the PCV publisher (Phase 7) to re-snapshot after key rotations.
	cmgr.OnKeyMaterialChanged = func() {
		eventsBus.Publish(events.Event{
			Topic:   events.TopicControlStoreCommit,
			Payload: events.ControlStoreCommit{Revision: 0},
		})
	}

	// Initialize storage manager for disk preparation and LVM lifecycle.
	execRunner := runner.ExecRunner{}
	diskPreparer := diskprep.NewPreparer(execRunner)
	storageMgr := storage.NewManager(diskPreparer, eventsBus, execRunner)

	// Timezone wrapper. Used by the X-Browser-Timezone middleware (one-shot
	// capture from the browser's IANA hint), the Settings → System → Timezone
	// HTTP endpoints, and the auto-unlock scheduler's pre-fire safety gate.
	timezoneMgr := timezone.NewManager(execRunner)

	// Initialize NBD server and DRBD resource manager for block-native volume stack.
	// On single-node deployments (no cluster), these are nil — the volume manager
	// uses a simplified stack: thin LV → LUKS → ext4 (no NBD/DRBD layers).
	// TODO: enable when cluster support is wired in.
	var nbdSrv *nbd.Server
	var drbdMgr *drbd.ResourceManager

	// Boot-mode probing shells out. Begin conservatively at Unknown and perform
	// the real observation only after the access listener is serving.
	onboardingMgr := onboarding.NewManager(storage.BootModeUnknown)
	installer := onboarding.NewInstaller(execRunner, events.NewBusProgressReporter(eventsBus), onboardingMgr)

	// Initialize PCV publisher and importer.
	pcvPub := pcv.NewPublisher(eventsBus, execRunner)
	pcvImp := pcv.NewImporter(execRunner)

	// Initialize app manager with filesystem state management
	svcMgr := services.NewServiceManager()
	decryptedEvents := events.NewBus()
	routeMgr := router.NewManager()
	remoteResolver := newServiceRemoteResolver(svcMgr)
	svcMgr.ObserveRuntimeEvents(eventsBus)
	svcMgr.SetEventBus(eventsBus)
	// TLS mux (loopback, remote-only) — created now, started when remote is configured
	tlsMux := services.NewTlsMux(svcMgr)
	// Wire ACME HTTP-01 handler into HTTP proxies (set after remote manager init)
	appMgr, err := app.NewAppManagerWithServices(podmanCLI, "", svcMgr, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to init app manager: %w", err)
	}
	appMgr.ObserveRuntimeEvents(decryptedEvents)
	appMgr.SetRouter(routeMgr)
	appMgr.SetProgressReporter(progressReporter)
	appMgr.SetEventBus(eventsBus)
	appMgr.SetTaskPressureNormal(func() bool {
		return taskGuard.Snapshot().AllowsAutomaticRecovery()
	})
	// SyncHost is wired post-construction below once GinServer is in scope.

	// Initialize persistence module (skeleton; concrete components wired later)
	persist, err := persistence.NewService(persistence.Options{
		Events:      eventsBus,
		Leadership:  leadershipReg,
		Consensus:   consensusMgr,
		Dispatcher:  dispatch,
		Crypto:      cmgr,
		StateDir:    stateDir,
		DataDir:     paths.CoreRoot(),
		Runner:      execRunner,
		LVMgr:       storageMgr.LVMVolumes(),
		PoolMgr:     storageMgr.LVMPool(),
		NBDSrv:      nbdSrv,
		DRBDMgr:     drbdMgr,
		FlattenFn:   appMgr.MakeFlattenFn(),
		ImageSizeFn: appMgr.MakeImageSizeFn(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to init persistence module: %w", err)
	}

	controlDir := persist.ControlVolume().MountDir
	if strings.TrimSpace(controlDir) == "" {
		return nil, fmt.Errorf("control volume mount unavailable")
	}
	tunnelAuth := tunnelauth.New(filepath.Join(controlDir, "tunnel-auth"))
	tlsMux.SetTunnelClientVerifier(tunnelAuth)
	// NOTE: Today we do not migrate existing app state into the control volume because we have
	// no pre-existing deployments. If that assumption changes we must add a migration path,
	// otherwise legacy installations would appear empty after upgrade.
	appMgr.SetStateBaseDir(controlDir)
	appMgr.SetLockReader(persist)
	appMgr.SetVolumeManager(persist.Volumes())
	if rootfs := persist.Rootfs(); rootfs != nil {
		appMgr.SetRootfsManager(rootfs)
	}
	svcMgr.SetLockReader(persist)

	// Set Gin to release mode for production (can be overridden by GIN_MODE env var)
	gin.SetMode(gin.ReleaseMode)

	// Dispatcher middleware slot available for metrics/auditing; lock/leader
	// enforcement is handled in persistence and managers to avoid duplication.

	mdnsDisabled := os.Getenv("PICCOLO_DISABLE_MDNS") == "1"
	var mdnsMgr *mdns.Manager
	if !mdnsDisabled {
		mdnsMgr = mdns.NewManager()
		// Wire the HTTP port to mDNS so SRV records advertise the correct port
		mdnsPort := 80
		if p := os.Getenv("PORT"); p != "" {
			if v, err := strconv.Atoi(p); err == nil && v > 0 {
				mdnsPort = v
			}
		}
		mdnsMgr.SetPort(mdnsPort)
		mdnsMgr.SetEventBus(eventsBus)
		mdnsMgr.ObserveServiceEndpoints(eventsBus)
	}

	catalogMgr := catalog.NewManager(os.Getenv("PICCOLO_APP_STORE_URL"), paths.CoreJoin("cache", "catalog"))

	s := &GinServer{
		appManager:          appMgr,
		serviceManager:      svcMgr,
		persistence:         persist,
		mdnsManager:         mdnsMgr,
		routeManager:        routeMgr,
		tlsMux:              tlsMux,
		tunnelAuth:          tunnelAuth,
		remoteResolver:      remoteResolver,
		events:              eventsBus,
		decryptedEvents:     decryptedEvents,
		progress:            progressReporter,
		leadership:          leadershipReg,
		supervisor:          sup,
		dispatcher:          dispatch,
		cryptoManager:       cmgr,
		storageMgr:          storageMgr,
		pcvPublisher:        pcvPub,
		pcvImporter:         pcvImp,
		healthTracker:       healthTracker,
		taskGuard:           taskGuard,
		taskCriticalCommit:  preconfigured.taskCriticalCommit,
		taskCensus:          preconfigured.taskCensus,
		taskRecoveryStart:   preconfigured.taskRecoveryStart,
		taskGuardDisabled:   preconfigured.taskGuardDisabled,
		unlockReady:         make(chan struct{}),
		unlockFatalRecovery: preconfigured.unlockFatalRecovery,
		version:             preconfigured.version,
		updateManager:       preconfigured.updateManager,
		catalogManager:      catalogMgr,
		onboardingMgr:       onboardingMgr,
		installer:           installer,
		execRunner:          execRunner,
		timezoneMgr:         timezoneMgr,
		provisioningState:   provisioning.New(onboardingMgr),
		lifecycle:           lifecycle.New(initialLifecycleState(cmgr)),
	}
	s.opCtx, s.opCancel = context.WithCancel(context.Background())
	s.taskResumeAccepting = true
	serverRef.Store(s)
	tlsMux.SetTunnelAuthDecisionRecorder(s.publishTunnelAuthDecision)

	// Wire catalog manifest sync now that GinServer is in scope. The adapter
	// implements app.SyncHost using the existing helpers on s.
	s.appManager.SetSyncHost(catalogSyncHost{server: s})

	// Per-IP rate limiter for public passkey/invite endpoints
	s.passkeyRateLimiter = newIPRateLimiter(10, 5*time.Minute)
	// Per-username password login rate limiter (D-12): 10 fails → 15-min lockout.
	// LRU-bounded at 10k usernames to cap memory under churn (AR-8).
	s.loginRateLimiter = newLoginRateLimiter(10, 15*time.Minute, 10000)

	// Initialize persistent terminal session manager
	s.terminalManager = terminal.NewManager()
	s.terminalManager.SetEventBus(eventsBus)

	// Seed baseline health statuses
	healthTracker.Setf("http", health.LevelOK, "HTTP server initialized")
	healthTracker.Setf("app-manager", health.LevelWarn, "app manager gated by lock state")
	healthTracker.Setf("service-manager", health.LevelOK, "service manager running")
	if mdnsDisabled {
		healthTracker.Setf("mdns", health.LevelWarn, "mdns disabled via PICCOLO_DISABLE_MDNS")
	} else {
		healthTracker.Setf("mdns", health.LevelOK, "mdns supervisor registered")
	}
	healthTracker.Setf("remote", health.LevelWarn, "remote manager initializing")
	healthTracker.Setf("persistence", health.LevelWarn, "control store locked")
	healthTracker.Setf("storage", health.LevelWarn, "storage awaiting disk preparation")
	healthTracker.Setf("update", health.LevelWarn, "update manager initializing")

	if !mdnsDisabled {
		s.supervisor.Register(supervisor.NewComponent("mdns", func(ctx context.Context) error {
			return s.mdnsManager.Start()
		}, func(ctx context.Context) error {
			return s.mdnsManager.Stop()
		}))
	}

	s.supervisor.Register(supervisor.NewComponent("service-manager", func(ctx context.Context) error {
		s.serviceManager.StartBackground()
		return nil
	}, func(ctx context.Context) error {
		s.serviceManager.Stop()
		return nil
	}))

	s.supervisor.Register(s.terminalManager)

	s.supervisor.Register(supervisor.NewComponent("app-manager", func(ctx context.Context) error {
		// Optional app restore/background convergence starts only after the
		// externally bound core access plane has reported Ready.
		return nil
	}, func(ctx context.Context) error {
		s.appManager.StopBackground()
		return nil
	}))

	s.supervisor.Register(storageMgr)
	// pcvPub must be registered after storageMgr: supervisor stops in reverse
	// order, so pcvPub flushes before storage locks.
	s.supervisor.Register(pcvPub)
	var poolQ poolguard.PoolQuerier
	if p := storageMgr.LVMPool(); p != nil {
		poolQ = p
	}
	pgrd := poolguard.New(poolQ, s.appManager, eventsBus)
	s.supervisor.Register(supervisor.NewComponent("pool-guard", pgrd.Start, pgrd.Stop))
	pressureMon := pressure.New(eventsBus, s.appManager)
	s.supervisor.Register(supervisor.NewComponent("resource-pressure", pressureMon.Start, pressureMon.Stop))
	s.supervisor.Register(supervisor.NewComponent("consensus", consensusMgr.Start, consensusMgr.Stop))
	s.supervisor.Register(newLeadershipObserver(eventsBus))
	s.supervisor.Register(supervisor.NewComponent("catalog", func(ctx context.Context) error {
		catalogMgr.ObserveLockState(decryptedEvents)
		return nil
	}, func(ctx context.Context) error {
		catalogMgr.Stop()
		return nil
	}))
	s.observeLockState(eventsBus)
	s.observeLeadership(eventsBus)
	s.observeRemoteConfig(eventsBus)
	s.observeProxyOIDCClients(eventsBus)
	s.observeStorageEvents(eventsBus)

	// Wire version to mDNS service metadata (after options are applied)
	if s.mdnsManager != nil && s.version != "" {
		s.mdnsManager.SetVersion(s.version)
	}

	// Initialize auth & sessions
	authRepo := persist.Control().Auth()
	authStorage := newPersistenceAuthStorage(authRepo)
	var am *authpkg.Manager
	if authStorage != nil {
		am, err = authpkg.NewManagerWithStorage(authStorage)
	} else {
		am, err = authpkg.NewManager(stateDir)
	}
	if err != nil {
		return nil, fmt.Errorf("auth manager init: %w", err)
	}
	s.authManager = am
	s.sessions = authpkg.NewSessionStore()
	s.authRepo = authRepo
	s.userManager = authpkg.NewUserManager(persist.Control().Users())
	if os.Getenv("PICCOLO_DISABLE_PASSKEY") != "1" {
		s.webauthnMgr = authpkg.NewWebAuthnManager(persist.Control().WebAuthnCredentials(), false)
		s.inviteMgr = authpkg.NewInviteManager(persist.Control().InviteTokens(), s.userManager)
	}

	// Construct the keyslot reconciler (RFC 20260510). Live id probes:
	// - slot 2: cryptoManager.RecoveryKeyID() reads the on-disk
	// SDEKRK fingerprint — stable signal across rotations.
	// - slot 1: fingerprint the admin user's password_hash from the
	// persistence Users repo. Empty when no admin user yet (fresh
	// device) — the reconciler short-circuits on empty live id.
	// Reconciler is started in Start() so the goroutine binds to the
	// long-lived server context.
	if persist != nil {
		s.keyslotReconciler = persist.NewKeyslotReconciler(persistence.KeyslotReconcilerOptions{
			LiveRecoveryKeyID: func() string {
				if s.cryptoManager == nil {
					return ""
				}
				return s.cryptoManager.RecoveryKeyID()
			},
			LivePasswordKeyID: func() string {
				if persist == nil {
					return ""
				}
				ctx, cancel := context.WithTimeout(s.serverContext(), 5*time.Second)
				defer cancel()
				u, err := persist.Control().Users().GetByUsername(ctx, "admin")
				if err != nil || u.PasswordHash == "" {
					return ""
				}
				return crypt.FingerprintPasswordHash(u.PasswordHash)
			},
			SDEKLoaded: func() bool {
				return s.cryptoManager != nil && s.cryptoManager.SDEKLoaded()
			},
			AuditFn: func(event string, fields map[string]any) {
				s.publishBackgroundAuditEvent(event, fields)
			},
		})
	}

	// Wire proxy auth dependencies (listener auth rules enforcement happens in services.ProxyManager).
	if svcMgr != nil {
		svcMgr.ProxyManager().SetAuthConfig(s.userManager, func(r *http.Request) (*authpkg.Session, bool) {
			if r == nil {
				return nil, false
			}
			// RFC 20260122 §6.1: Check port-based app session cookie first for non-default ports.
			// On port-based access the browser sends both piccolo_session and piccolo_app_session_p<port>;
			// the app cookie must take priority to avoid returning the portal session (wrong audience).
			if _, port, splitErr := net.SplitHostPort(r.Host); splitErr == nil && port != "80" && port != "443" {
				portCookie, portErr := r.Cookie("piccolo_app_session_p" + port)
				if portErr == nil && strings.TrimSpace(portCookie.Value) != "" {
					return s.sessions.Get(portCookie.Value)
				}
			}
			// Fallback to standard portal session cookie
			c, err := r.Cookie("piccolo_session")
			if err == nil && strings.TrimSpace(c.Value) != "" {
				return s.sessions.Get(c.Value)
			}
			return nil, false
		})

		svcMgr.ProxyManager().SetPortalOriginResolver(s.portalOriginForRequest)

		// OIDC authorize URL rewriting: set the stable LAN-based issuer origin
		// that the proxy rewrites to the correct portal for WAN requests.
		// Pass a closure so the value tracks hostname/IP changes (mDNS-disabled).
		svcMgr.ProxyManager().SetOIDCIssuerOrigin(func() string {
			return "http://" + s.oidcLocalHostname()
		})

		// RFC 20260112: alias-domain warnings for protected/headers strategies.
		// The callback receives host and DerivedHostLabel (not listener name).
		svcMgr.ProxyManager().SetAliasChecker(func(host, hostLabel string) bool {
			if s == nil || s.remoteManager == nil {
				return false
			}
			h := hostnamepkg.Normalize(host)
			if h == "" || hostLabel == "" {
				return false
			}
			for _, a := range s.remoteManager.ListAliases() {
				if strings.TrimSpace(a.Hostname) == "" {
					continue
				}
				if a.Listener != hostLabel {
					continue
				}
				aliasHost := hostnamepkg.Normalize(a.Hostname)
				if aliasHost != "" && strings.EqualFold(h, aliasHost) {
					return true
				}
			}
			return false
		})

		// RFC 20260122: Configure proxy OIDC for headers/protected auth strategies
		svcMgr.ProxyManager().SetSessionStore(s.sessions)
		svcMgr.ProxyManager().SetLocalHostnameGetter(func() string {
			if s.mdnsManager != nil {
				return s.mdnsManager.Hostname()
			}
			return "piccolo.local"
		})
		svcMgr.ProxyManager().SetProxyOIDCConfig(l7oidc.Config{
			SessionStore:    s.sessions,
			UserManager:     s.userManager,
			GetPortalOrigin: s.portalOriginForRequest,
			GetLocalHostname: func() string {
				if s.mdnsManager != nil {
					return s.mdnsManager.Hostname()
				}
				return "piccolo.local"
			},
			ExchangeCode: s.proxyOIDCExchangeCode,
			GetUserInfo:  s.proxyOIDCGetUserInfo,
			UserCanAccessApp: func(ctx context.Context, userID, appName string) (bool, error) {
				if s.userManager == nil {
					return false, errors.New("user manager unavailable")
				}
				return s.userManager.IsAppAllowed(ctx, userID, appName)
			},
			// X-Forwarded-Proto is NOT trusted anywhere: the TLS mux terminates
			// TLS and forwards cleartext HTTP via io.Copy — it never injects
			// HTTP headers. TLS is detected via RequestArrivedViaTLS
			// (r.TLS + proxy hints).
		})
	}

	// Remote manager — uses network-bootstrap dir on the core filesystem.
	networkBootstrapDir := paths.CoreJoin("network-bootstrap")
	if err := os.MkdirAll(networkBootstrapDir, 0o711); err != nil {
		return nil, fmt.Errorf("ensure network-bootstrap dir: %w", err)
	}
	// Widen from 0700 (pre-rootless default) so per-app users can traverse
	// to reach the internal CA cert that gets bind-mounted into containers.
	_ = os.Chmod(networkBootstrapDir, 0o711)
	remoteStorage := newBootstrapRemoteStorage(persist.Control().Remote(), networkBootstrapDir)
	var rm *remote.Manager
	if remoteStorage != nil {
		rm, err = remote.NewManagerWithStorage(remoteStorage, networkBootstrapDir)
	} else {
		rm, err = remote.NewManager(networkBootstrapDir)
	}
	if err != nil {
		return nil, fmt.Errorf("remote manager init: %w", err)
	}
	s.remoteManager = rm
	s.registerUnlockReloader(rm)
	rm.SetEventsBus(eventsBus)
	s.observeRemoteCertQueuing(eventsBus)
	s.observeRemotePortClaims(eventsBus)

	// Wire remote status provider for health aggregation (RFC 20260125)
	if rm != nil && svcMgr != nil {
		svcMgr.SetRemoteStatusProvider(&remoteStatusAdapter{rm: rm})
	}

	// Internal CA is initialized at Start() from network-bootstrap dir (pre-unlock).

	// Now that remote manager exists, wire ACME challenge handler and cert provider
	if rm != nil && svcMgr != nil {
		svcMgr.ProxyManager().SetAcmeHandler(rm.HTTPChallengeHandler())
		certProv := remote.NewFileCertProvider(rm.CertDirectory())
		// Add network-bootstrap cert dir for namek certs (available pre-unlock)
		certProv.AddFallbackDir(paths.CoreJoin("network-bootstrap", "remote", "certs"))
		identitySvcRef := &s.identityService // capture pointer for closure
		certProv.SetMissingHandler(func(host string) {
			if rm == nil {
				return
			}
			h := hostnamepkg.Normalize(host)
			if h == "" {
				return
			}

			// Namek cert recovery: if the missing cert is for the slug or custom hostname,
			// force-enqueue the specific cert so even "ok" inventory entries get reissued.
			if idSvc := *identitySvcRef; idSvc != nil && idSvc.IsEnrolled() && idSvc.IsEnabled() {
				cfg := idSvc.DeviceConfig()
				slugHost := normalizeHostname(cfg.Hostname)
				customHost := normalizeHostname(cfg.CustomFQDN())
				certDir := paths.CoreJoin("network-bootstrap", "remote", "certs")

				// Check slug hostname
				if slugHost != "" && (h == slugHost || strings.HasSuffix(h, "."+slugHost)) {
					wildcard := "*." + slugHost
					rm.EnqueueCertIssuance(remote.CertIssuanceRequest{
						ID: "namek-wildcard", Source: "namek", Solver: "dns-01",
						CertDir: certDir, CommonName: wildcard, Domains: []string{wildcard, slugHost},
						Reissue: true,
					})
					return
				}
				// Check custom hostname
				if customHost != "" && customHost != slugHost && (h == customHost || strings.HasSuffix(h, "."+customHost)) {
					wildcard := "*." + customHost
					rm.EnqueueCertIssuance(remote.CertIssuanceRequest{
						ID: "namek-custom-wildcard", Source: "namek", Solver: "dns-01",
						CertDir: certDir, CommonName: wildcard, Domains: []string{wildcard, customHost},
						Reissue: true,
					})
					return
				}
			}

			// Self-hosted per-hostname cert recovery (HTTP-01 only)
			st := rm.Status()
			if !st.Enabled || !strings.EqualFold(st.Solver, "http-01") {
				return
			}
			base := remoteBaseHostname(&st)
			if base == "" {
				return
			}
			portal := hostnamepkg.Normalize(st.PortalHostname)
			if portal != "" && h == portal {
				return
			}
			if !strings.HasSuffix(h, "."+base) {
				return
			}
			label := strings.TrimSuffix(h, "."+base)
			if i := strings.Index(label, "."); i != -1 {
				label = label[:i]
			}
			if label == "" || !hostnamepkg.IsValidDNSLabel(label) {
				return
			}
			// Only queue a cert if an active service endpoint exists for this label.
			// Without this check, any TLS connection to *.<base> (bots, scanners,
			// typos) would trigger real ACME issuance and leave orphaned certs.
			if _, ok := svcMgr.ResolveByHostLabel(label, 0); !ok {
				return
			}
			rm.EnqueueCertIssuance(remote.CertIssuanceRequest{
				ID: "host:" + h, Source: "self-hosted", Solver: "http-01",
				Domains: []string{h}, CommonName: h,
			})
		})
		tlsMux.SetCertProvider(certProv)
		s.certProvider = certProv
	}
	// TPM and identity service (RFC 20260312: namek-managed remote access)
	akStateDir := paths.CoreJoin("network-bootstrap", "tpm")
	swtpmStateDir := paths.CoreJoin("swtpm")
	_ = os.MkdirAll(akStateDir, 0o700)
	_ = os.MkdirAll(swtpmStateDir, 0o700)

	var tpmDevice tpm.Device
	var akRecovered bool
	tpmResult, recoveredFlag, tpmErr := tpm.OpenWithAKRecovery(akStateDir, swtpmStateDir)
	if tpmErr != nil {
		log.Printf("ERROR: TPM unavailable: %v (identity service will be limited)", tpmErr)
		healthTracker.Setf("tpm", health.LevelError, "TPM unavailable: %v", tpmErr)
	} else {
		tpmDevice = tpmResult.Device
		s.tpmResult = tpmResult
		akRecovered = recoveredFlag
		if akRecovered {
			log.Printf("WARN: tpm: stale AK blob was regenerated at boot; device will re-enroll with namek (if enabled)")
		}
		// Always set OK at boot — the TopicIdentityChanged subscriber below
		// drives transitions to warn/error if a re-enrollment actually runs.
		// This avoids a stale "re-enrolling" warn on fresh or disabled
		// devices where no re-enrollment is scheduled.
		healthTracker.Setf("tpm", health.LevelOK, "TPM available")
	}

	identityConfigPath := paths.CoreJoin("network-bootstrap", "remote", "identity.json")
	identitySvc := identity.NewService(identityConfigPath, tpmDevice)
	identitySvc.SetTPMDirs(akStateDir, swtpmStateDir)
	identitySvc.SetEventsBus(eventsBus)
	// SetAKRecovered must be called before supervisor.Register triggers Start().
	// Start() reads s.akRecovered to decide whether to schedule a background
	// re-enrollment; setting it after Start would silently no-op.
	identitySvc.SetAKRecovered(akRecovered)
	// Setup heartbeat decision. Three layers:
	//
	// 1. provisioningState.IsProvisioned() — durable, pre-unlock-readable
	// signal that this device finished first-run setup at any point in
	// its history. Backed by onboarding.json + reconcile-on-unlock so
	// it's correct across upgrades, crashes, and best-effort write
	// failures. See internal/provisioning/state.go.
	//
	// 2. Otherwise consult isSetupComplete (persistence query) under a
	// 5s budget. The timeout bounds Stop() shutdown latency in case a
	// hung store wedges the callback.
	//
	// 3. Fail-safe: a real persistence error returns true (stop — better
	// than leaking setup-mode visibility on a broken store). A timeout
	// returns false (keep heartbeating — better than silent vanishing
	// mid-setup; rows age out via the 2-min server TTL anyway).
	identitySvc.SetSetupCompleteCheck(func() bool {
		if s.provisioningState.IsProvisioned() {
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		complete, err := s.isSetupComplete(ctx)
		if err != nil {
			// ErrLocked + DeadlineExceeded → heartbeat continues (return
			// false). The device may legitimately be pre-unlock; silently
			// stopping the heartbeat would make it vanish from the setup
			// dashboard mid-session. Other errors → fail-safe stop (return
			// true) since a hard persistence error suggests the device is
			// in a state we can't reason about.
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, persistence.ErrLocked) {
				return false
			}
			return true
		}
		return complete
	})
	identitySvc.SetTPMReplacedHandler(func(old tpm.Device, newResult *tpm.OpenResult) {
		// Close the full OpenResult (Device + SwtpmProc) to avoid leaking
		// swtpm child processes on repeated AK recoveries.
		s.tpmMu.Lock()
		oldResult := s.tpmResult
		s.tpmResult = newResult
		s.tpmMu.Unlock()
		if oldResult != nil {
			oldResult.Close()
		} else if old != nil {
			// Fallback: no OpenResult tracked (shouldn't happen), close Device directly.
			old.Close()
		}
	})
	s.identityService = identitySvc

	// STUN service for public IP discovery (used by setup IP matching, future P2P).
	// Uses Nexus relay hosts as STUN servers when available.
	stunSvc := stunpkg.New()
	s.stunService = stunSvc
	s.supervisor.Register(stunSvc)

	// Seed STUN servers from relay-advertised services.
	if servers := identitySvc.DeviceConfig().STUNServers(); len(servers) > 0 {
		stunSvc.SetServers(servers)
	}
	// Keep STUN servers in sync when relay services change.
	identitySvc.SetRelayServicesChangedHandler(func(services map[string][]string) {
		if servers := services["stun"]; len(servers) > 0 {
			stunSvc.SetServers(servers)
		}
	})

	// Health tracker transitions for the "tpm" component when boot-time AK
	// recovery was invoked. This subscriber lives for the process lifetime
	// (drained by busUnsubs on shutdown) so a later suspended→active flip
	// can move the tracker from warn/error back to OK.
	if akRecovered {
		identityChangedCh, cancelIdentityChanged := eventsBus.SubscribeWithCancel(events.TopicIdentityChanged, 4)
		s.busUnsubs = append(s.busUnsubs, cancelIdentityChanged)
		go func() {
			for range identityChangedCh {
				switch identitySvc.Status().State {
				case "suspended":
					healthTracker.Setf("tpm", health.LevelError, "device suspended/revoked by namek")
				case "recovering":
					healthTracker.Setf("tpm", health.LevelWarn, "re-enrolling after AK recovery")
				default:
					healthTracker.Setf("tpm", health.LevelOK, "TPM available")
				}
			}
		}()
	}

	s.supervisor.Register(identitySvc)

	// Auto-unlock orchestrator (opt-in per-device). Constructed after the
	// identity service is wired so the deps closures can read its state.
	// Posture defaults to off — bringing this up does NOT change behavior
	// for devices that haven't opted in.
	isIdentityReady := func() bool {
		return identitySvc.IsEnrolled() &&
			identitySvc.IsEnabled() &&
			!identitySvc.IsSuspended() &&
			identitySvc.NamekClient() != nil
	}
	autounlockOrch, err := autounlock.New(autounlock.Deps{
		Manager: s.cryptoManager,
		NamekClient: func() autounlock.NamekEscrowClient {
			c := identitySvc.NamekClient()
			if c == nil {
				return nil
			}
			return c
		},
		GetDeviceID:     identitySvc.DeviceID,
		IsIdentityReady: isIdentityReady,
		// Event-driven wait: subscribes to identity.ready + identity.changed
		// so pickup wakes immediately on enrollment completion instead of
		// the 1s-polling fallback. Closes plan §"Post-boot pickup" step 3.
		// Caller (Orchestrator.waitForIdentity) pre-checks IsIdentityReady
		// before invoking, so the only fast-path needed here is the
		// post-subscribe re-check that closes the subscribe-after-flip race.
		WaitForIdentityReady: func(ctx context.Context, timeout time.Duration) bool {
			readyCh, cancelReady := eventsBus.SubscribeWithCancel(events.TopicIdentityReady, 4)
			defer cancelReady()
			changedCh, cancelChanged := eventsBus.SubscribeWithCancel(events.TopicIdentityChanged, 4)
			defer cancelChanged()
			deadline, cancelDeadline := context.WithTimeout(ctx, timeout)
			defer cancelDeadline()
			if isIdentityReady() {
				return true
			}
			for {
				select {
				case <-deadline.Done():
					return isIdentityReady()
				case <-readyCh:
					if isIdentityReady() {
						return true
					}
				case <-changedCh:
					if isIdentityReady() {
						return true
					}
				}
			}
		},
		PublishAudit: s.publishBackgroundAuditEvent,
	})
	if err != nil {
		// Auto-unlock is opt-in; failure to construct shouldn't deny boot
		// for disabled devices. Log and continue with autounlockOrch == nil
		// — the wiring sites (Stop Phase 0, Start pickup goroutine) all
		// nil-check before invoking.
		log.Printf("WARN: auto-unlock orchestrator init failed (feature disabled): %v", err)
	} else {
		s.autounlockOrch = autounlockOrch
		attachTaskPressureRestartContinuity(s.serverContext(), s.taskGuard, autounlockOrch)
		// Scheduler shares the same audit emit. Constructed alongside the
		// orchestrator; spawned in Start. updateManager adapter maps fast
		// snapshot readiness into the scheduler's small interface.
		s.autounlockScheduler = autounlock.NewScheduler(autounlock.SchedulerDeps{
			UpdateManager: &osUpdateManagerAdapter{inner: func() osUpdateManager { return s.updateManager }},
			PublishAudit:  s.publishBackgroundAuditEvent,
			// LoggedTZGate adds a once-per-lifetime WARN so operators can see
			// "gated waiting for timezone" without spelunking /etc/localtime.
			TZSafeToFire: autounlock.LoggedTZGate(s.timezoneMgr.IsSet),
		})
	}

	var netTransitions network.NetworkTransitionSource
	var netState network.NetworkStateSource

	// Network manager + supervisor. D-Bus may be unavailable on dev machines —
	// degrade gracefully, WiFi API returns available=false.
	//
	// The supervisor runs the probe-decide-act pipeline against its OWN
	// private dbus connection (F3-B1 fix — godbus signal dispatch is
	// connection-wide, so the manager's connection cannot be shared with
	// the supervisor's signal subscriptions without cross-talk).
	nmClient, nmErr := nmclient.NewDBusClient(execRunner)
	if nmErr != nil {
		log.Printf("WARN: network manager: D-Bus unavailable, WiFi disabled: %v", nmErr)
		healthTracker.Setf("network", health.LevelWarn, "D-Bus unavailable — WiFi disabled")
	} else {
		networkMgr := network.NewManager(nmClient, execRunner, eventsBus)
		networkMgr.SetHealthTracker(healthTracker)
		s.networkManager = networkMgr

		// Build the supervisor with a SystemState backed by the bus's
		// onboarding-state channel. Order matters: register networkMgr
		// FIRST so its Start runs (and SetPortalCallbacks is invoked)
		// before the supervisor's first tick can fire APEnter — otherwise
		// the hotspot would activate without a captive portal attached
		// and setting callbacks later would not backfill it.
		sys := network.NewBusSystemState(context.Background(), eventsBus)
		netSup, supErr := network.BuildSupervisor(context.Background(), execRunner, sys)
		if supErr != nil {
			log.Printf("WARN: net-supervisor: private bus init failed (%v) — supervisor disabled", supErr)
			s.supervisor.Register(networkMgr)
		} else {
			networkMgr.AttachSupervisor(netSup)
			netTransitions = netSup
			netState = netSup
			s.networkSupervisor = netSup
			s.supervisor.Register(networkMgr)
			// Start is deferred until after core Ready. The wrapper keeps reverse
			// shutdown ownership even when repeated-culprit recovery suppresses it.
			s.supervisor.Register(supervisor.NewComponent(netSup.Name(), func(context.Context) error {
				return nil
			}, netSup.Stop))
		}
		healthTracker.Setf("network", health.LevelWarn, "network manager initializing")
	}

	// Notify enrollment and STUN from the authoritative state source. The
	// initial established state wakes this path as well as later transitions.
	s.subscribeNetworkAvailability(netState, func() {
		identitySvc.NotifyNetworkUp()
		stunSvc.Trigger()
	})

	// Self-hosted adapter (existing)
	var nexusAdapter nexusclient.Adapter
	if os.Getenv("PICCOLO_NEXUS_USE_STUB") == "1" {
		nexusAdapter = nexusclient.NewStub()
	} else {
		nexusAdapter = nexusclient.NewBackendAdapter(routeMgr, remoteResolver,
			nexusclient.WithAdapterEventHandler(rm.RelayEventHandler()),
		)
	}
	// Persisted aliases are desired configuration, not proof that an app route
	// exists in this process. Portal aliases are core access; app aliases enter
	// relay registration only while ServiceManager retains their proven route.
	rm.SetAliasPublicationFilter(func(alias nexusclient.AliasEntry) bool {
		return nexusAliasPublicationEligible(svcMgr, alias)
	})
	rm.SetNexusAdapter(nexusAdapter)
	svcMgr.SetFirewallManager(firewall.NewFirewalldManager()) // falls back to no-op stub if firewall-cmd absent
	rm.SetPortClaimProvider(svcMgr)
	svcMgr.SetRuntimePublicationCallbacks(func(ctx context.Context) error {
		// Local resolver and TLS mux denial is synchronous and precedes the
		// bounded external adapter withdrawal.
		s.refreshRemoteRuntime()
		return rm.RefreshPortClaimsContext(ctx)
	}, func() {
		// Resume commits active routes before this callback is invoked.
		s.refreshRemoteRuntime()
		rm.RefreshPortClaims()
	})
	s.subscribeSelfHostedNetworkTransitions(netTransitions, rm)
	s.subscribeLANNetworkTransitions(netTransitions)

	// Namek adapter (new, with TPM token provider) — owned by GinServer
	if os.Getenv("PICCOLO_NEXUS_USE_STUB") != "1" {
		namekTP := identity.NewNamekTokenProvider(identitySvc.NamekClient, identitySvc.HandleTokenError)
		s.namekAdapter = nexusclient.NewBackendAdapter(routeMgr, remoteResolver,
			nexusclient.WithAdapterTokenProvider(namekTP),
			nexusclient.WithAdapterName("piccolo-namek"),
			nexusclient.WithAdapterEventHandler(rm.RelayEventHandler()),
		)

		// Register namek orchClient in remote manager's source-agnostic registry
		s.namekACME = identity.NewNamekACMEClient(identitySvc.NamekClient)
		rm.RegisterOrchClient("namek", s.namekACME)

		// Domain management client for alias domain lifecycle with namek
		s.namekDomainClient = identity.NewNamekDomainClient(identitySvc.NamekClient)

	}

	// Subscribe to identity events for namek adapter state changes.
	// TopicIdentityReady fires on boot when an already-enrolled device starts;
	// TopicIdentityChanged fires on enrollment, enable/disable, hostname change.
	identityReadyCh, cancelReady := eventsBus.SubscribeWithCancel(events.TopicIdentityReady, 8)
	identityChangedCh, cancelChanged := eventsBus.SubscribeWithCancel(events.TopicIdentityChanged, 8)
	s.busUnsubs = append(s.busUnsubs, cancelReady, cancelChanged)
	var namekNetworkWakeCh <-chan struct{}
	var namekNetworkDoneCh <-chan struct{}
	if netTransitions != nil {
		var cancelNamekNetwork func()
		namekNetworkWakeCh, namekNetworkDoneCh, cancelNamekNetwork = s.networkTransitionWakeChannel(netTransitions)
		s.busUnsubs = append(s.busUnsubs, cancelNamekNetwork)
	}
	namekNetworkRetryTimer := time.NewTimer(time.Hour)
	if !namekNetworkRetryTimer.Stop() {
		<-namekNetworkRetryTimer.C
	}
	var namekNetworkRetryC <-chan time.Time
	scheduleNamekNetworkRetry := func() {
		if namekNetworkRetryC != nil && !namekNetworkRetryTimer.Stop() {
			select {
			case <-namekNetworkRetryTimer.C:
			default:
			}
		}
		namekNetworkRetryTimer.Reset(networkTransitionRecoveryInterval)
		namekNetworkRetryC = namekNetworkRetryTimer.C
	}
	stopNamekNetworkRetry := func() {
		if namekNetworkRetryC != nil && !namekNetworkRetryTimer.Stop() {
			select {
			case <-namekNetworkRetryTimer.C:
			default:
			}
		}
		namekNetworkRetryC = nil
	}
	go func() {
		defer namekNetworkRetryTimer.Stop()
		// Seed with current state to avoid spurious "activated" log on boot.
		var lastLoggedState string
		if s.identityService != nil {
			lastLoggedState = s.identityService.Status().State
		}
		var namekNetworkGeneration uint64
		var namekNetworkState network.NetworkTransitionState
		var namekNetworkRetry networkTransitionRetry
		for {
			identityWake := false
			networkWake := false
			networkRetryWake := false
			select {
			case _, ok := <-identityReadyCh:
				if !ok {
					identityReadyCh = nil
				} else {
					identityWake = true
				}
			case _, ok := <-identityChangedCh:
				if !ok {
					identityChangedCh = nil
				} else {
					identityWake = true
				}
			case _, ok := <-namekNetworkWakeCh:
				if !ok {
					namekNetworkWakeCh = nil
				} else {
					networkWake = true
				}
			case <-namekNetworkDoneCh:
				namekNetworkWakeCh = nil
				namekNetworkDoneCh = nil
			case <-namekNetworkRetryC:
				networkRetryWake = true
			}
			if identityReadyCh == nil && identityChangedCh == nil && namekNetworkWakeCh == nil {
				return
			}

			// Drain + debounce: coalesce rapid identity events into a single
			// applyNamekState call. Multiple events often arrive in quick
			// succession (enrollment + endpoint sync, hostname + cache update).
			// Processing each individually would restart the adapter redundantly
			// and burst Namek nonce requests past the 2 req/IP/s rate limit.
			const identityEventDebounce = 200 * time.Millisecond
			debounce := time.NewTimer(identityEventDebounce)
		drainLoop:
			for {
				select {
				case _, ok := <-identityReadyCh:
					if !ok {
						identityReadyCh = nil
						continue // shutdown signal, don't extend debounce
					}
					identityWake = true
					if !debounce.Stop() {
						<-debounce.C
					}
					debounce.Reset(identityEventDebounce)
				case _, ok := <-identityChangedCh:
					if !ok {
						identityChangedCh = nil
						continue // shutdown signal, don't extend debounce
					}
					identityWake = true
					if !debounce.Stop() {
						<-debounce.C
					}
					debounce.Reset(identityEventDebounce)
				case _, ok := <-namekNetworkWakeCh:
					if !ok {
						namekNetworkWakeCh = nil
						continue // shutdown signal, don't extend debounce
					}
					networkWake = true
					if !debounce.Stop() {
						<-debounce.C
					}
					debounce.Reset(identityEventDebounce)
				case <-namekNetworkDoneCh:
					namekNetworkWakeCh = nil
					namekNetworkDoneCh = nil
					continue // shutdown signal, don't extend debounce
				case <-namekNetworkRetryC:
					networkRetryWake = true
					continue // timer wake, don't extend debounce
				case <-debounce.C:
					break drainLoop
				}
			}
			debounce.Stop()

			// Both channels may have closed during drain.
			if identityReadyCh == nil && identityChangedCh == nil && namekNetworkWakeCh == nil {
				return
			}

			var restartReasons []network.NetworkTransitionReason
			forceNetworkRestart := false
			if networkWake && netTransitions != nil {
				if delta, ok := netTransitions.TransitionDeltaSince(namekNetworkGeneration); ok {
					namekNetworkGeneration = delta.ToGeneration
					namekNetworkState = delta.Current
					if reasons := remoteRelevantNetworkTransitionReasons(delta); len(reasons) > 0 {
						namekNetworkRetry.add(reasons, time.Now())
						forceNetworkRestart = true
					}
				}
			}
			if namekNetworkRetry.hasPending() && s.remoteManager != nil {
				switch {
				case networkTransitionRetrySatisfiedByConnectedRelay(forceNetworkRestart, &namekNetworkRetry, s.remoteManager.RelayConnectedByName(namekRelayName)):
					namekNetworkRetry.clear()
					stopNamekNetworkRetry()
				case namekNetworkRetry.expired(time.Now()):
					log.Printf("WARN: server: namek network transition recovery expired (reasons=%s)", networkTransitionReasonString(namekNetworkRetry.reasons()))
					namekNetworkRetry.clear()
					stopNamekNetworkRetry()
				case !networkTransitionRemoteUsable(namekNetworkState):
					if !namekNetworkRetry.hasAttempted() {
						log.Printf("INFO: server: namek network transition recovery pending; uplink not usable yet (reasons=%s)", networkTransitionReasonString(namekNetworkRetry.reasons()))
						stopNamekNetworkRetry()
						break
					}
					log.Printf("INFO: server: dropping namek network transition recovery; uplink no longer usable (reasons=%s)", networkTransitionReasonString(namekNetworkRetry.reasons()))
					namekNetworkRetry.clear()
					stopNamekNetworkRetry()
				case !s.namekNetworkTransitionExpectedActive():
					namekNetworkRetry.clear()
					stopNamekNetworkRetry()
				case namekNetworkRetry.shouldRestart():
					restartReasons = takeNamekNetworkTransitionRestart(&namekNetworkRetry)
					scheduleNamekNetworkRetry()
				case networkRetryWake || networkWake:
					// The adapter's backend clients own reconnect attempts after
					// the one transition-triggered restart. Keep observing without
					// cancelling a handshake that outlasts this timer interval.
					scheduleNamekNetworkRetry()
				}
			}
			if identityWake || len(restartReasons) > 0 {
				s.applyNamekState(restartReasons...)
			}
			// Log identity state change to remote activity log (only on actual transitions)
			if s.remoteManager != nil && s.identityService != nil {
				ids := s.identityService.Status()
				if ids.State != lastLoggedState {
					lastLoggedState = ids.State
					var msg string
					switch ids.State {
					case "active":
						msg = "Namek remote access activated"
					case "disabled":
						msg = "Namek remote access disabled"
					case "suspended":
						msg = "Namek identity suspended by server"
					case "not_enrolled":
						msg = "Namek identity reset"
					}
					if msg != "" {
						s.logNamekEvent("info", "%s", msg)
					}
				}
			}
		}
	}()

	remote.RegisterHandlers(dispatch, rm)
	s.healthTracker.Setf("remote", health.LevelOK, "remote manager ready")
	// Init secure loopback before refreshing remote runtime so that securePort
	// is known when resolvePortalPort() configures the TLS mux upstream target.
	if err := s.initSecureLoopback(); err != nil {
		return nil, fmt.Errorf("secure loopback init: %w", err)
	}

	// Update manager (MicroOS transactional-update)
	if s.updateManager == nil {
		um, err := update.NewManager(
			update.WithCurrentVersion(s.version),
			update.WithHealthReporter(func(level health.Level, msg string) {
				s.healthTracker.Setf("update", level, "%s", msg)
			}),
		)
		if err != nil {
			s.stopSecureLoopback(context.Background())
			return nil, fmt.Errorf("update manager init: %w", err)
		}
		s.updateManager = um
	}
	s.healthTracker.Setf("update", health.LevelOK, "update manager ready")

	// Register the update watchdog. It blocks until context is cancelled.
	s.supervisor.Register(supervisor.NewComponent("os-update-watchdog", func(ctx context.Context) error {
		// Optional child-producing update probes start after core Ready.
		return nil
	}, func(ctx context.Context) error {
		// Cancellation is handled by the context passed to Watch
		return nil
	}))

	// Register the systemd service-level watchdog. Pings systemd at WatchdogSec/2
	// to prove piccolod is not stuck (e.g. D-state from btrfs hang). No-op when
	// WatchdogSec is not set in the service file (dev/test).
	s.supervisor.Register(supervisor.NewComponent("systemd-watchdog", func(ctx context.Context) error {
		go s.runWatchdogLoop(ctx)
		return nil
	}, nil))

	// (Simplified) No dynamic port publish/unpublish wiring; allow dial to fail gracefully.

	// Bring up only the persisted portal base here. App aliases are installed
	// after typed app observation restores their local routes.
	s.refreshRemotePortalRuntime()

	s.staticCache = newStaticAssetCache(webassets.FS, "web")

	s.setupGinRoutes()
	constructionComplete = true
	return s, nil
}

// Start runs the Gin HTTP server and starts mDNS advertising.
func (s *GinServer) Start() error {
	port := os.Getenv("PORT")
	if port == "" {
		port = "80"
	}

	listener, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return fmt.Errorf("bind external HTTP listener: %w", err)
	}
	s.httpSrv = &http.Server{
		Addr:              ":" + port,
		Handler:           s.router,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          newFilteredErrorLogger(),
	}

	if err := s.supervisor.Start(context.Background()); err != nil {
		_ = listener.Close()
		return fmt.Errorf("failed to start runtime components: %w", err)
	}

	s.startSecureLoopback()

	// Initialize internal CA and HTTPS listener from network-bootstrap dir (pre-unlock).
	// This ensures HTTPS is available for the unlock page and CA download.
	if err := s.ensureInternalCA(); err != nil {
		log.Printf("WARN: internal CA initialization failed (HTTPS unavailable): %v", err)
	} else {
		s.refreshServerCertSANs()
		s.startInternalHTTPSListener()
		s.subscribeCertRefresh()
	}

	log.Printf("INFO: Starting piccolod server with Gin on http://localhost:%s", port)
	readyListener := newAcceptReadyListener(listener)
	serveErr := make(chan error, 1)
	go func() {
		err := s.httpSrv.Serve(readyListener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()
	select {
	case <-readyListener.accepting:
		// The external HTTP server is now inside its accept loop.
	case err := <-serveErr:
		if err == nil {
			return errors.New("external HTTP server stopped before entering accept loop")
		}
		return fmt.Errorf("external HTTP server failed before entering accept loop: %w", err)
	}

	// Notify only after the appliance's sole access plane is accepting.
	// Optional app, storage, update, and unlock owners have not started
	// child-producing recovery yet.
	if sent, err := daemon.SdNotify(false, daemon.SdNotifyReady); err != nil {
		log.Printf("WARN: Failed to notify systemd of readiness: %v", err)
	} else if sent {
		log.Printf("INFO: Notified systemd that service is ready")
	}
	// Release only the startup-ordering latch. A task Warning, Critical, or
	// unavailable monitor keeps the independent pressure latch fenced.
	pressure.DefaultAdmission.OpenStartup()
	s.startOwnersAfterCoreReady()
	return <-serveErr
}

func (s *GinServer) startOwnersAfterCoreReady() {
	if s.taskRecoveryStart != nil {
		go s.taskRecoveryStart(s.serverContext(), s)
		return
	}
	go s.startOptionalOwners()
}

// startOptionalOwners runs only after core access is bound, systemd Ready, and
// its accept loop has been launched. Recovery startup is owned by the cmd
// callback and never enters this normal bulk path.
func (s *GinServer) startOptionalOwners() {
	// Initial pass drains crash-safe keyslot work left by an earlier process.
	// The reconciler claims ownership around each actual pass.
	if s.keyslotReconciler != nil {
		s.keyslotReconciler.Start(s.serverContext())
	}

	// Auto-unlock pickup runs alongside the locked, already-serving HTTP plane.
	if s.autounlockOrch != nil {
		pickupCtx, pickupCancel := context.WithCancel(s.serverContext())
		s.autounlockPickupCancel = pickupCancel
		runPickup := func() {
			releaseOwner := pressure.BeginLifecycleOwner("autounlock")
			defer releaseOwner()
			s.autounlockOrch.RunPickup(pickupCtx, func(ctx context.Context) error {
				_, err := s.completeAutomaticUnlockChain(ctx)
				return err
			})
		}
		go runPickup()
	}
	if s.autounlockScheduler != nil {
		go s.autounlockScheduler.Run(s.serverContext())
	}

	bootCtx := pressure.WithWorkClass(s.serverContext(), pressure.WorkStorage)
	bootMode, err := storage.DetectBootMode(bootCtx, s.execRunner)
	if err != nil {
		log.Printf("WARN: post-Ready boot mode detection failed: %v", err)
	} else {
		s.onboardingMgr.SetBootMode(bootMode)
	}
	s.startOptionalStoragePreparation()

	// Storage preparation and automatic pickup are allowed while locked. Every
	// decrypted optional owner below this point waits for the coordinator's
	// post-Ready signal; a raw persistence unlock event cannot release it.
	if !s.waitForUnlockReady(s.serverContext()) {
		return
	}
	if s.catalogManager != nil {
		if err := s.catalogManager.EnsureCacheDir(); err != nil {
			log.Printf("WARN: catalog cache dir creation after lifecycle Ready failed: %v", err)
		}
	}
	s.decryptedOwnersStarted.Store(true)

	if s.appManager != nil {
		s.appManager.RestoreServices(s.serverContext())
		s.refreshRemoteRuntime()
		s.appManager.StartBackground()
	}
	if s.networkSupervisor != nil {
		if err := s.networkSupervisor.Start(s.serverContext()); err != nil {
			log.Printf("WARN: network supervisor start after core Ready failed: %v", err)
		}
	}
	if s.updateManager != nil {
		go func() {
			if err := s.updateManager.Watch(s.serverContext()); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("WARN: update watchdog exited: %v", err)
			}
		}()
	}
}

func (s *GinServer) waitForUnlockReady(ctx context.Context) bool {
	if s == nil || s.lifecycle == nil {
		return true
	}
	if s.unlockReady == nil {
		return s.lifecycle.IsReady()
	}
	select {
	case <-s.unlockReady:
		return s.lifecycle.IsReady()
	case <-ctx.Done():
		return false
	}
}

// onUnlockChainReady runs only after a successful body won the atomic
// completion decision and lifecycle Ready was committed. The initial optional-
// owner barrier closes after reload work; later unlocks publish one filtered
// event so app/catalog observers never act on raw persistence unlock alone.
func (s *GinServer) onUnlockChainReady() {
	if s == nil {
		return
	}
	if s.healthTracker != nil {
		s.healthTracker.Setf("persistence", health.LevelOK, "control store unlocked")
		s.healthTracker.Setf("app-manager", health.LevelOK, "app manager ready")
	}
	s.nudgeRootfsMaintenance()
	if s.persistence != nil {
		if volumes := s.persistence.Volumes(); volumes != nil {
			if monitor, ok := volumes.(persistence.WorkspaceResizeMonitor); ok {
				monitor.StartWorkspaceResizeMonitor()
			}
		}
	}
	if s.decryptedOwnersStarted.Load() && s.decryptedEvents != nil {
		s.decryptedEvents.Publish(events.Event{
			Topic:   events.TopicLockStateChanged,
			Payload: events.LockStateChanged{Locked: false},
		})
	}
	if s.unlockReady != nil {
		s.unlockReadyOnce.Do(func() { close(s.unlockReady) })
	}
}

const (
	defaultRootfsMaintenanceRetryInterval  = 30 * time.Second
	defaultRootfsMaintenanceAttemptTimeout = 10 * time.Minute
)

func (s *GinServer) runRootfsMaintenancePass(ctx context.Context) error {
	if s.rootfsMaintenancePass != nil {
		return s.rootfsMaintenancePass(ctx)
	}
	if s.persistence == nil {
		return nil
	}
	rootfs := s.persistence.Rootfs()
	if rootfs == nil {
		return nil
	}
	return rootfs.RunPhysicalMaintenance(ctx)
}

func (s *GinServer) nudgeRootfsMaintenance() {
	if s == nil {
		return
	}

	s.rootfsMaintenanceMu.Lock()
	serverCtx := s.serverContext()
	if serverCtx.Err() != nil || (s.lifecycle != nil && !s.lifecycle.IsReady()) {
		s.rootfsMaintenanceMu.Unlock()
		return
	}
	if s.rootfsMaintenanceDone == nil {
		ctx, cancel := context.WithCancel(serverCtx)
		done := make(chan struct{})
		nudge := make(chan struct{}, 1)
		retryInterval := s.rootfsMaintenanceRetryInterval
		if retryInterval <= 0 {
			retryInterval = defaultRootfsMaintenanceRetryInterval
		}
		attemptTimeout := s.rootfsMaintenanceAttemptTimeout
		if attemptTimeout <= 0 {
			attemptTimeout = defaultRootfsMaintenanceAttemptTimeout
		}
		s.rootfsMaintenanceCancel = cancel
		s.rootfsMaintenanceDone = done
		s.rootfsMaintenanceNudge = nudge
		go s.runRootfsMaintenanceWorker(ctx, done, nudge, retryInterval, attemptTimeout)
	}
	nudge := s.rootfsMaintenanceNudge
	s.rootfsMaintenanceMu.Unlock()

	select {
	case nudge <- struct{}{}:
	default:
	}
}

func (s *GinServer) runRootfsMaintenanceWorker(
	ctx context.Context,
	done chan struct{},
	nudge <-chan struct{},
	retryInterval, attemptTimeout time.Duration,
) {
	defer close(done)
	select {
	case <-ctx.Done():
		return
	case <-nudge:
	}
	for {
		started := time.Now()
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		err := s.runRootfsMaintenancePass(attemptCtx)
		cancel()
		duration := time.Since(started)
		switch {
		case errors.Is(err, context.Canceled) && ctx.Err() != nil:
			return
		case err != nil:
			log.Printf("WARN: post-Ready rootfs maintenance failed after %s: %v", duration, err)
			if s.healthTracker != nil {
				s.healthTracker.Setf("rootfs-maintenance", health.LevelWarn, "last pass failed after %s: %v", duration.Round(time.Millisecond), err)
			}
		default:
			log.Printf("INFO: post-Ready rootfs maintenance completed in %s", duration)
			if s.healthTracker != nil {
				s.healthTracker.Setf("rootfs-maintenance", health.LevelOK, "last pass completed in %s", duration.Round(time.Millisecond))
			}
		}

		timer := time.NewTimer(retryInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return
		case <-nudge:
			if !timer.Stop() {
				<-timer.C
			}
		case <-timer.C:
		}
	}
}

func (s *GinServer) cancelAndJoinRootfsMaintenance(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.rootfsMaintenanceMu.Lock()
	cancel := s.rootfsMaintenanceCancel
	done := s.rootfsMaintenanceDone
	s.rootfsMaintenanceMu.Unlock()
	if cancel == nil || done == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
	case <-ctx.Done():
		return fmt.Errorf("join rootfs maintenance: %w", ctx.Err())
	}
	s.rootfsMaintenanceMu.Lock()
	if s.rootfsMaintenanceDone == done {
		s.rootfsMaintenanceCancel = nil
		s.rootfsMaintenanceDone = nil
		s.rootfsMaintenanceNudge = nil
	}
	s.rootfsMaintenanceMu.Unlock()
	return nil
}

// TaskPressureSnapshot exposes the guard's bounded current state to the
// process-level volatile-marker clearer without transferring ownership.
func (s *GinServer) TaskPressureSnapshot() pressure.TaskSnapshot {
	if s == nil || s.taskGuard == nil {
		return pressure.TaskSnapshot{State: pressure.TaskPressureUnavailable, ReasonCode: pressure.ReasonMonitorUnavailable}
	}
	return s.taskGuard.Snapshot()
}

// RestartUnlockContinuity exposes the provider-neutral continuity capability
// to the process-level fatal owner without leaking identity or Namek details.
func (s *GinServer) RestartUnlockContinuity() autounlock.RestartUnlockContinuity {
	if s == nil || s.autounlockOrch == nil {
		return nil
	}
	return s.autounlockOrch
}

func (s *GinServer) startOptionalStoragePreparation() {
	if s.storageMgr == nil || s.onboardingMgr == nil {
		return
	}
	switch {
	case s.onboardingMgr.BootMode() == storage.BootModeInternal:
		log.Printf("INFO: internal boot detected; starting disk preparation")
		s.storageMgr.StartPartitioningAsync(s.serverContext())
	case s.onboardingMgr.State() == onboarding.StateTryPiccolo ||
		s.onboardingMgr.State() == onboarding.StateComplete:
		log.Printf("INFO: returning USB user (state=%s); starting disk preparation", s.onboardingMgr.State())
		s.storageMgr.StartPartitioningAsync(s.serverContext())
	default:
		if s.storageMgr.IsPreviouslySetUp(s.serverContext()) {
			log.Printf("INFO: previously set up system detected on %s boot; auto-advancing onboarding", s.onboardingMgr.BootMode())
			if err := s.onboardingMgr.Choose(onboarding.StateTryPiccolo); err != nil {
				log.Printf("WARN: failed to auto-advance onboarding: %v", err)
			}
			s.storageMgr.StartPartitioningAsync(s.serverContext())
		} else {
			log.Printf("INFO: boot mode is %s, onboarding state is %s; deferring disk preparation to onboarding",
				s.onboardingMgr.BootMode(), s.onboardingMgr.State())
		}
	}
}

// runWatchdogLoop pings the systemd service-level watchdog at half the
// configured WatchdogSec interval. If piccolod gets stuck (e.g. all threads
// blocked in D-state during a btrfs hang), pings stop and systemd restarts
// the service. The loop is a no-op when WatchdogSec is not configured.
func (s *GinServer) runWatchdogLoop(ctx context.Context) {
	interval, err := daemon.SdWatchdogEnabled(false)
	if err != nil || interval == 0 {
		log.Printf("INFO: systemd watchdog not configured, skipping keepalive loop")
		return
	}
	tick := interval / 2
	if tick <= 0 {
		tick = interval
	}
	log.Printf("INFO: systemd watchdog enabled, pinging every %s (timeout=%s)", tick, interval)
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var notifyFailed bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := daemon.SdNotify(false, daemon.SdNotifyWatchdog); err != nil && !notifyFailed {
				log.Printf("WARN: watchdog ping failed (suppressing future errors): %v", err)
				notifyFailed = true
			}
		}
	}
}

// Stop gracefully shuts down the server and all its components using a
// three-phase approach: FENCE (close listeners), DRAIN (stop apps/work),
// CLEANUP (unmount volumes).
// The context is used for overall timeout control during shutdown.
func (s *GinServer) Stop(ctx context.Context) error {
	log.Printf("INFO: Beginning graceful shutdown...")
	s.stopTaskPressureResumeAdmission()

	// Phase 0: pre-shutdown auto-unlock ceremony.
	// namekStopped flips FIRST so identity-event subscribers (applyNamekState)
	// see the flag at their entry guard and bail, rather than racing the
	// ceremony's namek HTTPS call. Pickup goroutine's context is canceled
	// before ceremony so a slow namek round-trip in pickup releases the
	// orchestrator mutex promptly. The namek HTTPS client itself stays alive
	// — only stopNamekAdapter (next line) tears it down. Ceremony failure
	// does NOT block shutdown; it logs and proceeds.
	s.namekStopped.Store(true)
	if s.autounlockPickupCancel != nil {
		s.autounlockPickupCancel()
	}
	if s.autounlockOrch != nil {
		if err := s.autounlockOrch.RunCeremony(ctx); err != nil {
			log.Printf("WARN: auto-unlock ceremony failed: %v", err)
		}
	}
	s.stopNamekAdapter()

	// Unsubscribe event bus observers
	for _, cancel := range s.busUnsubs {
		cancel()
	}
	s.busUnsubs = nil
	if s.remoteManager != nil {
		s.remoteManager.ClearRelayState("piccolo-namek")
	}

	// Cancel in-flight domain reconciliation to prevent stale network calls during shutdown
	s.namekMu.Lock()
	if s.namekReconcileStop != nil {
		s.namekReconcileStop()
		s.namekReconcileStop = nil
	}
	s.namekMu.Unlock()

	// Notify systemd that we're stopping
	if sent, err := daemon.SdNotify(false, daemon.SdNotifyStopping); err != nil {
		log.Printf("WARN: Failed to notify systemd of stopping: %v", err)
	} else if sent {
		log.Printf("INFO: Notified systemd that service is stopping")
	}

	// ── Phase 1: FENCE (5s) ─────────────────────────────────────────────
	// Close all listeners to stop accepting new connections and drain in-flight requests.
	log.Printf("INFO: Phase 1/3: FENCE — closing listeners")
	httpServers := []*http.Server{s.httpSrv, s.secureSrv, s.internalSrv}
	fenceCtx, fenceCancel := context.WithTimeout(ctx, 5*time.Second)
	defer fenceCancel()
	if err := shutdownHTTPServers(fenceCtx, httpServers...); err != nil {
		log.Printf("WARN: HTTP server fence drain: %v", err)
	}
	s.secureSrv = nil
	s.secureListener = nil
	s.securePort.Store(0)
	s.internalSrv = nil
	if s.certRefreshUnsub != nil {
		s.certRefreshUnsub()
		s.certRefreshUnsub = nil
	}
	log.Printf("INFO: Phase 1/3: FENCE complete")

	// Cancel in-flight mutating handlers (using opContext). Placed after FENCE
	// so handlers get the 5s drain window to complete naturally. Any handler
	// still owning lifecycle work is force-canceled here so DRAIN can join it.
	if s.opCancel != nil {
		s.opCancel()
	}
	if s.appManager != nil {
		s.appManager.FenceAndCancelBackground()
	}

	// Rootfs maintenance and task-pressure resume are independent owners.
	// Cancel and join both under one pre-drain budget instead of spending the
	// same shutdown allowance serially.
	preDrainCtx, preDrainCancel := context.WithTimeout(ctx, shutdownPreDrainTimeout)
	preDrainErr := joinShutdownOwners(
		preDrainCtx,
		func(ctx context.Context) error {
			return shutdownHTTPServers(ctx, httpServers...)
		},
		s.cancelAndJoinRootfsMaintenance,
		s.waitTaskPressureResume,
	)
	preDrainCancel()
	if preDrainErr != nil {
		return fmt.Errorf("join pre-drain background owners: %w", preDrainErr)
	}

	// Stop the keyslot reconciler with a bounded budget. Per RFC D7 the
	// kill+add pair runs under context.WithoutCancel so an in-flight
	// per-volume rotation completes even after Stop signals; StopCtx
	// caps that wait at 30s so a hung cryptsetup cannot wedge the
	// remaining shutdown sequence (FENCE→DRAIN→CLEANUP).
	if s.keyslotReconciler != nil {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.keyslotReconciler.StopCtx(stopCtx)
		stopCancel()
	}

	// ── Phase 2: DRAIN (60s) ────────────────────────────────────────────
	// Stop app event observers, reconciliation, containers, and detach app volumes.
	log.Printf("INFO: Phase 2/3: DRAIN — stopping apps and background work")
	drainCtx, drainCancel := context.WithTimeout(ctx, shutdownAppDrainTimeout)
	defer drainCancel()
	if s.appManager != nil {
		if err := s.appManager.StopRuntimeEventsContext(drainCtx); err != nil {
			return fmt.Errorf("drain app runtime event work: %w", err)
		}
		if err := s.appManager.StopAllApps(drainCtx); err != nil {
			return fmt.Errorf("drain apps before persistence shutdown: %w", err)
		}
	}
	if err := drainCtx.Err(); err != nil {
		return fmt.Errorf("app drain deadline: %w", err)
	}
	s.oidcProviderMu.Lock()
	if s.oidcProvider != nil {
		s.oidcProvider.Storage().Close()
	}
	s.oidcProviderMu.Unlock()
	log.Printf("INFO: Phase 2/3: DRAIN complete")

	// ── Phase 3: CLEANUP ────────────────────────────────────────────────
	// Stop supervisor components (mDNS goodbye, services) and unmount volumes.
	log.Printf("INFO: Phase 3/3: CLEANUP — supervisor stop and volume unmount")
	if err := s.supervisor.Stop(ctx); err != nil {
		log.Printf("WARN: Failed to stop components cleanly: %v", err)
	}
	if s.persistence != nil {
		if err := s.persistence.Shutdown(ctx); err != nil {
			return fmt.Errorf("shutdown persistence: %w", err)
		}
	}
	// Close TPM device (identity service does NOT own TPM lifecycle)
	s.tpmMu.Lock()
	tr := s.tpmResult
	s.tpmResult = nil
	s.tpmMu.Unlock()
	if tr != nil {
		if err := tr.Close(); err != nil {
			log.Printf("WARN: TPM close: %v", err)
		}
	}
	log.Printf("INFO: Phase 3/3: CLEANUP complete")

	log.Printf("INFO: Graceful shutdown completed")
	return nil
}

func (s *GinServer) portalOriginForRequest(r *http.Request) string {
	if s == nil || r == nil {
		return ""
	}

	// WAN via Nexus proxy: RemoteAddr is loopback. Use the resolver to map
	// the request Host to its portal hostname — source-agnostic (works for both
	// self-hosted and namek traffic without knowing which adapter delivered it).
	remoteHost, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(remoteHost); ip != nil && ip.IsLoopback() {
		if s.remoteResolver != nil {
			if portal := s.remoteResolver.PortalHostForRequest(canonicalHost(r.Host)); portal != "" {
				return "https://" + portal
			}
		}
	}

	scheme := "http"
	if s.isSecureRequest(r) || services.RequestArrivedViaTLS(r) {
		scheme = "https"
	}
	defaultPort := 80
	if scheme == "https" {
		defaultPort = 443
	}

	// Use piccolod's portal port (PORT), not the app listener port from r.Host.
	envPort := 80
	if p := os.Getenv("PORT"); p != "" {
		if v, err := strconv.Atoi(p); err == nil && v > 0 {
			envPort = v
		}
	}
	portalPort := 0
	switch scheme {
	case "http":
		portalPort = envPort
	case "https":
		// When the request arrived over TLS (r.TLS or secureContextKeyInstance), the scheme
		// is https. PORT typically reflects the HTTP listener (e.g. 80); do not
		// append :80 to an https origin.
		if envPort != 80 {
			portalPort = envPort
		}
	}

	host := ""
	// Honor access mode: if the request arrived via IP, use that IP as the portal
	// host instead of the mDNS hostname. Validate via LocalAddrContextKey to ensure
	// the claimed Host IP matches the actual interface that received the connection.
	reqHost := canonicalHost(r.Host)
	if reqIP := net.ParseIP(reqHost); reqIP != nil && !reqIP.IsLoopback() {
		if localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
			if localHost, _, err := net.SplitHostPort(localAddr.String()); err == nil {
				if localIP := net.ParseIP(localHost); localIP != nil && localIP.Equal(reqIP) {
					host = reqHost
				}
			}
		}
	}
	if host == "" && s.mdnsManager != nil {
		host = strings.TrimSpace(s.mdnsManager.Hostname())
	}
	// Fail-closed: do NOT echo reqHost here unvalidated — a spoofed Host
	// header would flow into any redirect target built from this function.
	// Fall through to server-known outbound IP instead.
	if host == "" {
		host = getPreferredOutboundIP()
	}
	if host == "" {
		return ""
	}
	if portalPort != 0 && portalPort != defaultPort {
		host = net.JoinHostPort(host, strconv.Itoa(portalPort))
	} else if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		// Bracket bare IPv6 for valid URI syntax when port is omitted (default port).
		// net.JoinHostPort handles this in the non-default-port branch above.
		host = "[" + host + "]"
	}
	return scheme + "://" + host
}

// setupGinRoutes defines all API endpoints using Gin router.
func (s *GinServer) setupGinRoutes() {
	r := gin.New()
	// For API routes, prefer deterministic 404s over implicit redirects.
	r.RedirectTrailingSlash = false
	r.RedirectFixedPath = false

	// Add basic middleware
	r.Use(gin.Logger())
	r.Use(gin.Recovery())
	// LAN host routing must run BEFORE gzip and security headers:
	// 1. Before gzip: proxied app responses are already compressed; gzip middleware
	// would strip Content-Encoding and corrupt the response.
	// 2. Before security headers: avoid portal-only headers (e.g., X-Frame-Options: DENY,
	// Cross-Origin-Embedder-Policy) leaking into app responses.
	r.Use(s.lanHostRoutingMiddleware())
	r.Use(gzip.Gzip(gzip.DefaultCompression))
	r.Use(s.corsMiddleware())
	r.Use(s.httpsRedirectMiddleware())
	r.Use(s.securityHeadersMiddleware())
	// Note: timezoneCaptureMiddleware is intentionally NOT registered here.
	// It runs only on the authed group (post-session) so pre-auth public
	// surface (/system/boot, /crypto/status, /health/live, /oauth/*,
	// /.well-known/acme-challenge/*, LAN-routed app traffic) cannot seed
	// the device timezone via X-Browser-Timezone. A first-touch attacker
	// on the same LAN would otherwise pick the device's wall-clock zone
	// for the auto-reboot scheduler.

	// Optional: OpenAPI request validation (enabled when validator is initialized)
	if s.apiValidator == nil {
		// Try lazy init based on env var
		if os.Getenv("PICCOLO_API_VALIDATE") == "1" {
			if v, err := newOpenAPIValidator(); err == nil {
				s.apiValidator = v
			} else {
				log.Printf("OpenAPI validation disabled: %v", err)
			}
		}
	}
	if s.apiValidator != nil {
		r.Use(s.apiValidator.Middleware())
	}

	// ACME HTTP-01 challenge for portal hostname
	r.GET("/.well-known/acme-challenge/:token", func(c *gin.Context) {
		if s.remoteManager == nil {
			c.Status(http.StatusNotFound)
			return
		}
		h := s.remoteManager.HTTPChallengeHandler()
		if h == nil {
			c.Status(http.StatusNotFound)
			return
		}
		// Delegate to handler (ensures correct content-type and body)
		h.ServeHTTP(c.Writer, c.Request)
	})

	// OIDC Discovery
	r.GET("/.well-known/openid-configuration", s.handleOIDCDiscovery)

	// OIDC Endpoints
	r.GET("/oauth/authorize", s.handleOIDCAuthorize)
	r.POST("/oauth/authorize", s.handleOIDCAuthorize) // Support POST for form submissions
	r.POST("/oauth/token", s.handleOIDCToken)
	r.GET("/oauth/jwks", s.handleOIDCJwks)
	r.GET("/oauth/userinfo", s.handleOIDCUserinfo)
	r.POST("/oauth/userinfo", s.handleOIDCUserinfo)
	r.POST("/oauth/revoke", s.handleOIDCRevoke)
	r.POST("/oauth/introspect", s.handleOIDCIntrospect)
	r.GET("/oauth/logout", s.handleOIDCLogout)
	r.POST("/oauth/logout", s.handleOIDCLogout)

	// Emergency middleware: block most API access when storage is in emergency mode.
	r.Use(s.emergencyMiddleware())

	// API v1 group
	v1 := r.Group("/api/v1")
	{
		// --- LAN-only public endpoints (no auth, blocked over remote tunnel) ---
		lanPublic := v1.Group("/")
		lanPublic.Use(s.allowLANOnly())

		// OpenAPI spec — dev tooling, no reason to expose over internet.
		lanPublic.GET("/openapi.yaml", func(c *gin.Context) {
			if b, err := loadOpenAPISpec(); err == nil {
				c.Data(http.StatusOK, "application/yaml; charset=utf-8", b)
			} else {
				c.JSON(http.StatusNotFound, gin.H{"error": "spec not found"})
			}
		})

		// Onboarding — only relevant during initial LAN setup.
		lanPublic.GET("/system/onboarding", s.handleOnboardingStatus)
		lanPublic.POST("/system/onboarding", s.handleOnboardingChoice)
		lanPublic.GET("/storage/disks", s.handleOnboardingDisks)
		lanPublic.GET("/system/install-progress/stream", s.handleInstallProgressStream)
		lanPublic.POST("/system/install-to-disk", s.handleInstallToDisk)
		lanPublic.POST("/system/reboot", s.handleOnboardingReboot)

		// Crypto recovery — LAN-only; remote users unlock via /crypto/unlock.
		lanPublic.POST("/crypto/reset-password", s.handleCryptoResetPassword)
		lanPublic.GET("/crypto/recovery-key", s.handleCryptoRecoveryStatus)

		// Crypto setup: nonce validated inside handler (proves LAN-originated setup).
		// No network middleware — the setup nonce is the trust anchor. The nonce was
		// minted by setup-hostname (LAN-only), so a valid nonce proves physical access.
		// NOT gated by requireSetupState — the handler is idempotent and needed
		// for partial-setup recovery after reboot (crypto initialized but no admin user).
		v1.POST("/crypto/setup", s.handleCryptoSetup)

		// Setup hostname: LAN-only + pre-crypto-init only.
		// Must be LAN-only so the returned nonce proves physical access.
		// If this were IP-match accessible, a CGNAT co-tenant could mint a nonce.
		lanPublic.POST("/identity/setup-hostname", s.requireSetupState(), s.handleSetupHostname)

		// Remote readiness: polled by the frontend after hostname claim to wait
		// for relay + cert before redirecting to the remote domain.
		lanPublic.GET("/identity/remote-readiness", s.requireSetupState(), s.handleRemoteReadiness)

		// Emergency status — /system/boot already returns emergency info for remote callers.
		lanPublic.GET("/system/emergency", s.handleEmergencyStatus)

		// PCV import — device recovery, LAN-only.
		lanPublic.POST("/system/pcv/import", s.handlePCVImport)

		// Diagnostic log download (LAN-only, gated by error health state)
		lanPublic.GET("/system/diagnostic-log", s.requireUnhealthy(), s.handleDiagnosticLog)

		// --- Public endpoints (no auth, accessible from LAN and remote) ---

		// Auth & sessions
		v1.GET("/auth/session", s.handleAuthSession)
		v1.GET("/auth/initialized", s.handleAuthInitialized)
		v1.GET("/auth/validate-next", s.handleAuthValidateNext)
		v1.POST("/auth/login", s.handleAuthLogin)
		v1.GET("/auth/login-options", s.handleLoginOptions)

		// Passkey login
		v1.POST("/auth/passkey/login/begin", s.handlePasskeyLoginBegin)
		v1.POST("/auth/passkey/login/finish", s.handlePasskeyLoginFinish)

		// Invite
		v1.GET("/auth/invite/:token", s.handleValidateInvite)
		v1.POST("/auth/invite/:token/passkey/begin", s.handleInvitePasskeyBegin)
		v1.POST("/auth/invite/:token/passkey/finish", s.handleInvitePasskeyFinish)

		// Boot directive — single source of truth for UI routing.
		v1.GET("/system/boot", s.handleBoot)

		// Crypto status/unlock — must work remotely (reboot while away).
		v1.GET("/crypto/status", s.handleCryptoStatus)
		v1.POST("/crypto/unlock", s.handleCryptoUnlock)

		// Health probes
		v1.GET("/health/live", s.handleHealthLive)
		v1.GET("/health/ready", s.handleGinReadinessCheck)

		// Network discovery (returns empty on remote — graceful degradation)
		v1.GET("/network/peers", s.handleNetworkPeers)

		// CA certificate download (needed before login for HTTPS setup)
		v1.GET("/system/ca.crt", s.handleCADownload)

		// Icon proxy (public catalog metadata)
		v1.GET("/catalog/:name/icon", s.handleGinCatalogIcon)

		// --- All other API endpoints require session + CSRF ---
		authed := v1.Group("/")
		authed.Use(s.requireSession())
		authed.Use(s.csrfMiddleware())
		// One-shot X-Browser-Timezone capture runs ONLY on authenticated
		// requests — closes the pre-auth attacker-seeds-TZ surface that a
		// global r.Use(...) would expose.
		authed.Use(s.timezoneCaptureMiddleware())

		// Remote status and health detail — no pre-login consumers.
		authed.GET("/remote/status", s.handleRemoteStatus)
		authed.GET("/health/detail", s.handleHealthDetail)

		// Create Admin-only group
		admin := authed.Group("/")
		admin.Use(s.requireAdmin())

		// Crypto recovery endpoints (session required)
		admin.POST("/crypto/recovery-key/generate", s.handleCryptoRecoveryGenerate)
		admin.POST("/crypto/recovery-key/ack", s.handleCryptoRecoveryKeyAck)
		admin.POST("/tunnels/certificates", s.requireUnlocked(), s.handleTunnelCertificateIssue)

		// Auto-unlock surface — requires unlocked + admin. GET returns state +
		// has_outstanding_blob; PUT applies a partial update with cleanup on
		// disable; DELETE is sugar for PUT enabled=false; POST /test runs the
		// namek round-trip without touching SDEK or blob.
		admin.GET("/security/auto-unlock", s.requireUnlocked(), s.handleAutoUnlockGet)
		admin.PUT("/security/auto-unlock", s.requireUnlocked(), s.handleAutoUnlockPut)
		admin.DELETE("/security/auto-unlock", s.requireUnlocked(), s.handleAutoUnlockDelete)
		admin.POST("/security/auto-unlock/test", s.requireUnlocked(), s.handleAutoUnlockTest)

		// System timezone (Settings → System → Timezone). Get is unlocked-
		// independent (read of /etc/localtime); Put runs `timedatectl
		// set-timezone` and is admin-gated.
		admin.GET("/system/timezone", s.handleSystemTimezoneGet)
		admin.PUT("/system/timezone", s.requireUnlocked(), s.handleSystemTimezonePut)
		admin.GET("/capabilities", s.requireUnlocked(), s.handleGinCapabilityList)
		admin.PUT("/capabilities/:capability/default", s.requireUnlocked(), s.handleGinCapabilityDefault)

		// App management endpoints
		apps := authed.Group("/apps")
		{
			// Read-only / User-specific access (Handlers must enforce filtering)
			apps.GET("/check-instance", s.handleGinAppCheckInstance)
			apps.GET("", s.handleGinAppList)
			apps.GET("/:name/config", s.requireAdmin(), s.handleGinAppConfigGet)
			apps.GET("/:name", s.handleGinAppGet)
			apps.GET("/:name/services", s.handleGinServicesByApp)
			apps.GET("/:name/listeners/:listener/health", s.handleGinListenerHealth)
			apps.GET("/:name/logs", s.handleGinAppLogs)
			apps.GET("/:name/logs/stream", s.handleGinAppLogStream)
			apps.GET("/:name/logs/download", s.handleGinAppLogDownload)

			// Admin-only actions
			apps.POST("", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppInstall)
			apps.POST("/configure", s.requireAdmin(), s.handleGinAppConfigure)
			apps.POST("/preflight", s.requireAdmin(), s.handleGinAppPreflight)
			apps.DELETE("/:name", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppUninstall)
			apps.POST("/:name/manifest/configure", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppManifestConfigure)
			apps.POST("/:name/manifest/dry-run", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppManifestDryRun)
			apps.POST("/:name/manifest/update", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppManifestUpdate)
			apps.POST("/:name/config/dry-run", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppConfigDryRun)
			apps.POST("/:name/config/apply", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppConfigApply)
			apps.PATCH("/:name/listeners", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppUpdateListeners)
			apps.POST("/:name/start", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppStart)
			apps.POST("/:name/stop", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppStop)
			apps.POST("/:name/update", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppUpdate)
			apps.POST("/:name/transition/access-repair", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppTransitionAccessRepair)
			apps.POST("/:name/transition/finish-cleanup", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppTransitionFinishCleanup)
			apps.POST("/:name/transition/metadata-retry", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppTransitionMetadataRetry)
			apps.POST("/:name/rollback", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppRollback)
			apps.POST("/:name/clone", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppClone)
			apps.GET("/:name/clones", s.requireAdmin(), s.handleGinAppListClones)
			// Persistent container terminal sessions (Admin only)
			apps.POST("/:name/terminal/sessions", s.requireAdmin(), s.handleCreateWorkspaceTerminalSession)
			apps.GET("/:name/terminal/sessions", s.requireAdmin(), s.handleListWorkspaceTerminalSessions)
			apps.DELETE("/:name/terminal/sessions/:id", s.requireAdmin(), s.handleDeleteWorkspaceTerminalSession)
			apps.GET("/:name/terminal/sessions/:id/attach", s.requireAdmin(), s.handleAttachWorkspaceTerminalSession)
			apps.POST("/:name/resize-storage", s.requireUnlocked(), s.requireAdmin(), s.handleAppResizeStorage)

			// Catalog manifest sync controls (Admin only).
			apps.GET("/:name/sync/status", s.requireAdmin(), s.handleGinAppSyncStatus)
			apps.POST("/:name/sync/disable", s.requireAdmin(), s.handleGinAppSyncDisable)
			apps.POST("/:name/sync/enable", s.requireAdmin(), s.handleGinAppSyncEnable)
			apps.POST("/:name/sync/trigger", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppSyncTrigger)
			apps.POST("/:name/sync/refresh-context", s.requireUnlocked(), s.requireAdmin(), s.handleGinAppSyncRefreshContext)
		}

		// Image search (Admin only)
		admin.GET("/images/search", s.handleImageSearch)

		// System logs (Admin only)
		admin.GET("/system/logs/stream", s.handleGinSystemLogStream)

		// Diagnostic log download (Admin only, always available)
		admin.GET("/system/admin/diagnostic-log", s.handleDiagnosticLog)
		admin.GET("/system/network-check", s.handleNetworkCheck)
		admin.GET("/system/storage-check", s.handleStorageCheck)
		admin.GET("/system/storage-diagnostics", s.handleStorageDiagnostics)

		// Active tasks discovery (Admin only)
		admin.GET("/tasks/active", s.handleActiveTasks)

		// Task progress (Admin only?) - Maybe standard user needs to see progress of their own actions?
		// But they can't trigger actions. So Admin only is safe.
		// Actually, let's allow it for now as it's harmless read-only.
		authed.GET("/events/progress/stream", s.handleGinTaskProgressStream)

		// Unified event stream - streams app status, listener health, remote config, certificates
		authed.GET("/events/stream", s.handleGinEventStream)

		// Remote config endpoints (Admin only)
		remote := admin.Group("/remote")
		{
			remote.POST("/configure", s.handleRemoteConfigure)
			remote.POST("/managed/configure", s.handleRemoteManagedConfigure)
			remote.POST("/disable", s.handleRemoteDisable)
			remote.POST("/rotate", s.handleRemoteRotate)
			remote.POST("/preflight", s.handleRemotePreflight)
			remote.GET("/aliases", s.handleRemoteAliasesList)
			remote.POST("/aliases", s.handleRemoteAliasesCreate)
			remote.DELETE("/aliases/:id", s.handleRemoteAliasesDelete)
			remote.POST("/aliases/:id/verify-namek", s.handleRemoteAliasesVerifyNamek)
			remote.GET("/certificates", s.handleRemoteCertificatesList)
			remote.POST("/certificates/:id/renew", s.handleRemoteCertificateRenew)
			remote.GET("/events", s.handleRemoteEvents)
			remote.GET("/nexus-guide", s.handleRemoteGuideInfo)
			remote.POST("/nexus-guide/verify", s.handleRemoteGuideVerify)
		}

		// Identity / namek endpoints (Admin only)
		s.registerIdentityRoutes(admin)

		// Typed network status and WiFi management (Admin only,
		// same-network or LAN).
		networkStatus := admin.Group("/network")
		networkStatus.Use(s.allowLANOrSamePublicIP())
		networkStatus.GET("/status", s.handleNetworkStatus)

		wifi := admin.Group("/wifi")
		wifi.Use(s.allowLANOrSamePublicIP())
		{
			wifi.POST("/scan", s.handleWifiScan)
			wifi.POST("/connect", s.handleWifiConnect)
			wifi.POST("/disconnect", s.handleWifiDisconnect)
			wifi.GET("/ap", s.handleWifiAPStatus)
			wifi.POST("/ap/suppress", s.handleWifiAPSuppress)
		}

		// PCV export/import (Admin only)
		admin.POST("/system/pcv/publish", s.requireUnlocked(), s.handlePCVPublish)
		admin.GET("/system/pcv/export", s.requireUnlocked(), s.handlePCVExport)

		// Auth-only endpoints (Accessible to all logged-in users)
		authed.POST("/auth/logout", s.handleAuthLogout)
		authed.POST("/auth/password", s.handleAuthPassword)
		authed.POST("/auth/staleness/ack", s.handleAuthStalenessAck)
		authed.GET("/auth/csrf", s.handleAuthCSRF)
		authed.POST("/oauth/resume", s.handleOIDCResume)

		// Passkey management (authenticated)
		authed.POST("/auth/passkey/register/begin", s.handlePasskeyRegisterBegin)
		authed.POST("/auth/passkey/register/finish", s.handlePasskeyRegisterFinish)
		authed.GET("/auth/passkeys", s.handleListPasskeys)
		authed.DELETE("/auth/passkeys/:id", s.handleDeletePasskey)
		authed.PATCH("/auth/passkeys/:id", s.handleRenamePasskey)

		// UI telemetry (Admin only)
		admin.POST("/telemetry/log", s.handleTelemetryLog)

		// Persistent terminal sessions (Admin only)
		termSessions := admin.Group("/terminal/sessions")
		{
			termSessions.POST("", s.handleCreateHostTerminalSession)
			termSessions.GET("", s.handleListHostTerminalSessions)
			termSessions.DELETE("/:id", s.handleDeleteHostTerminalSession)
			termSessions.GET("/:id/attach", s.handleAttachHostTerminalSession)
		}

		// OS updates (Admin only)
		updates := admin.Group("/updates/os")
		{
			updates.GET("", s.handleOSUpdateStatus)
			updates.POST("/apply", s.requireUnlocked(), s.handleOSUpdateApply)
			updates.POST("/rollback", s.requireUnlocked(), s.handleOSUpdateRollback)
			updates.POST("/reboot", s.requireUnlocked(), s.handleOSUpdateReboot)
		}

		// User management (Admin only)
		users := admin.Group("/users")
		{
			users.GET("", s.handleListUsers)
			users.POST("", s.handleCreateUser)
			users.POST("/invite", s.handleCreateInvite)
			users.GET("/:id", s.handleGetUser)
			users.PUT("/:id", s.handleUpdateUser)
			users.DELETE("/:id", s.handleDeleteUser)
			users.POST("/:id/password", s.handleSetUserPassword)
			users.POST("/:id/reinvite", s.handleReinviteUser)
		}

		// Catalog (read-only) - Allow standard users to view catalog?
		// RFC says "Restricted to allowed_apps".
		// If they can't install, viewing catalog is useless or maybe confusing.
		// Let's restrict to Admin for now to be safe.
		admin.GET("/catalog", s.handleGinCatalog)
		admin.GET("/catalog/categories", s.handleGinCatalogCategories)
		admin.GET("/catalog/:name/template", s.handleGinCatalogTemplate)
		// Icon proxy is registered below outside admin group (public, read-only)

		// Services list (Needs filtering)
		authed.GET("/services", s.handleGinServicesAll)
	}

	// Admin routes
	r.GET("/version", s.handleGinVersion)

	// Static file serving for web UI and fallback
	r.NoRoute(func(c *gin.Context) {
		if c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead {
			requestedPath := c.Request.URL.Path
			if isSuspiciousPath(requestedPath) {
				c.Status(http.StatusNotFound)
				return
			}
			if strings.HasPrefix(requestedPath, "/api/") || strings.HasPrefix(requestedPath, "/oauth/") {
				c.Status(http.StatusNotFound)
				return
			}
			if strings.HasSuffix(requestedPath, "/") {
				requestedPath += "entry.html"
			}

			fspath := "web" + requestedPath
			if _, err := fs.Stat(webassets.FS, fspath); err != nil {
				fspath = "web/entry.html"
			}
			if etag := s.staticCache.ETag(fspath); etag != "" {
				c.Header("Cache-Control", cachePolicy(fspath))
				c.Header("ETag", etag)
			}
			c.FileFromFS(fspath, http.FS(webassets.FS))
		} else {
			c.Status(http.StatusNotFound)
		}
	})

	s.router = r
}

// suspiciousPathPrefixes are path prefixes commonly probed by automated scanners.
// Matching requests are rejected with 404 before the SPA catch-all can serve them
// as 200 (which signals the scanner that the resource exists).
// NOTE: /.well-known paths are registered as explicit Gin routes and never reach NoRoute.
var suspiciousPathPrefixes = []string{
	"/.env", "/.git", "/.svn", "/.htaccess", "/.htpasswd", "/.ds_store",
	"/.aws", "/.docker", "/.ssh", "/.npmrc",
	"/wp-admin", "/wp-content", "/wp-includes", "/wp-login",
	"/server-status", "/server-info", "/phpinfo", "/actuator",
}

// suspiciousPathSubstrings are substrings that indicate scanner probes regardless of position.
var suspiciousPathSubstrings = []string{
	"wp-config",
}

func isSuspiciousPath(path string) bool {
	lp := strings.ToLower(path)
	for _, prefix := range suspiciousPathPrefixes {
		if strings.HasPrefix(lp, prefix) {
			return true
		}
	}
	for _, sub := range suspiciousPathSubstrings {
		if strings.Contains(lp, sub) {
			return true
		}
	}
	return false
}

// handleGinServicesAll returns all service endpoints across apps
func (s *GinServer) handleGinServicesAll(c *gin.Context) {
	eps := s.serviceManager.GetAll()
	out := make([]gin.H, 0, len(eps))
	portalHosts := s.portalHosts()

	// Filter for standard users
	var allowedApps map[string]struct{}
	if sess := s.getSessionFromContext(c); sess != nil && sess.Role != "admin" {
		if s.userManager != nil {
			user, err := s.userManager.Get(c.Request.Context(), sess.UserID)
			if err != nil {
				writeGinSuccess(c, []gin.H{}, "Found 0 services")
				return
			}
			allowedApps = make(map[string]struct{})
			for _, id := range user.AllowedApps {
				allowedApps[id] = struct{}{}
			}
		}
	}

	for _, ep := range eps {
		if allowedApps != nil {
			if _, ok := allowedApps[ep.App]; !ok {
				continue
			}
		}
		out = append(out, s.formatServiceEndpoint(c, ep, portalHosts))
	}
	c.JSON(http.StatusOK, gin.H{"services": out})
}

// handleGinServicesByApp returns services for a single app
func (s *GinServer) handleGinServicesByApp(c *gin.Context) {
	name := c.Param("name")

	// Check access for standard users
	if sess := s.getSessionFromContext(c); sess != nil && sess.Role != "admin" {
		if s.userManager != nil {
			allowed, err := s.userManager.IsAppAllowed(c.Request.Context(), sess.UserID, name)
			if err != nil || !allowed {
				writeGinError(c, http.StatusForbidden, "Access denied")
				return
			}
		}
	}

	eps, err := s.serviceManager.GetByApp(name)
	if err != nil {
		writeGinError(c, http.StatusNotFound, err.Error())
		return
	}
	out := make([]gin.H, 0, len(eps))
	svcPortalHosts := s.portalHosts()
	for _, ep := range eps {
		formatted := s.formatServiceEndpoint(c, ep, svcPortalHosts)
		// Add listener health status (RFC 20260125)
		formatted["health"] = s.computeListenerHealth(ep)
		out = append(out, formatted)
	}
	c.JSON(http.StatusOK, gin.H{"services": out})
}

func (s *GinServer) formatServiceEndpoint(c *gin.Context, ep services.ServiceEndpoint, portalHosts []string) gin.H {
	remoteHost := s.contextAwareRemoteHost(c, ep, portalHosts)
	var remoteHostValue interface{}
	if remoteHost != "" {
		remoteHostValue = remoteHost
	}
	scheme := determineScheme(ep.Flow, ep.Protocol)
	lanPortURL := s.determineLocalURL(c, ep, scheme)

	result := gin.H{
		"app":                   ep.App,
		"name":                  ep.Name,
		"guest_port":            ep.GuestPort,
		"host_port":             ep.HostBind,
		"public_port":           ep.PublicPort,
		"remote_ports":          ep.RemotePorts,
		"remote_host":           remoteHostValue,
		"flow":                  ep.Flow,
		"protocol":              ep.Protocol,
		"primary":               ep.Primary,
		"derived_host_label":    ep.DerivedHostLabel,
		"middleware":            ep.Middleware,
		"scheme":                scheme,
		"requires_tls_mux_auth": ep.RequiresTLSMuxAuth,
		"local_url":             lanPortURL, // Keep for backward compatibility
		"lan_port_url":          lanPortURL, // New explicit name
	}

	if ep.Auth != nil {
		result["auth"] = ep.Auth
	}
	if ep.PortClaim != nil {
		result["port_claim"] = *ep.PortClaim
	}

	// Add host-based URLs only for HTTP/WS listeners (per RFC 20260114)
	if ep.DerivedHostLabel != "" && !ep.RequiresTLSMuxAuth {
		// LAN host URL: only if mDNS is enabled (mdnsManager is nil when disabled)
		if s.mdnsManager != nil {
			lanBase := s.mdnsManager.Hostname()
			// RFC 20260122 §4.4: Use 2-level mDNS format with hyphen separator
			lanHostname := hostnamepkg.DeriveLANHostname(ep.DerivedHostLabel, lanBase)
			// Honor request scheme: host-based URLs route through the :443 TLS mux
			// when the portal is on HTTPS, so return https:// directly instead of
			// forcing every frontend consumer to upgrade the scheme.
			lanScheme := scheme
			if s.isSecureRequest(c.Request) && (scheme == "http" || scheme == "ws") {
				if scheme == "http" {
					lanScheme = "https"
				} else {
					lanScheme = "wss"
				}
			}
			lanHostURL := fmt.Sprintf("%s://%s", lanScheme, lanHostname)
			result["lan_host_url"] = lanHostURL
		}

		// remote_url: context-aware, derived from the portal matching the request's Host header.
		// Used by the UI for iframe embedding so the app opens on the same nexus the user arrived through.
		if remoteHost != "" {
			result["remote_url"] = "https://" + remoteHost
		}

		// remote_hosts: complete list across all active portals. Used by the network tab
		// to show every access point. Not context-aware — always returns all portals.
		if allHosts := allRemoteHostsForEndpoint(ep, portalHosts); len(allHosts) > 0 {
			result["remote_hosts"] = allHosts
		}
	}

	// Add request-independent LAN fallback URL (RFC 20260125)
	// This is used by UI for "Access Locally" overlay when remote access is degraded.
	if ep.DerivedHostLabel != "" && s.mdnsManager != nil && !ep.RequiresTLSMuxAuth {
		// Host-based fallback via mDNS
		lanBase := s.mdnsManager.Hostname()
		lanHostname := hostnamepkg.DeriveLANHostname(ep.DerivedHostLabel, lanBase)
		result["lan_fallback_url"] = fmt.Sprintf("%s://%s", scheme, lanHostname)
	} else if !ep.RequiresTLSMuxAuth {
		// Port-based fallback using device's preferred outbound IP
		// Use computed scheme to match listener protocol (http/https/ws/wss)
		if deviceIP := getPreferredOutboundIP(); deviceIP != "" {
			result["lan_fallback_url"] = fmt.Sprintf("%s://%s:%d", scheme, deviceIP, ep.PublicPort)
		}
	}

	return result
}

func (s *GinServer) determineLocalURL(c *gin.Context, ep services.ServiceEndpoint, scheme string) *string {
	r := c.Request
	if ep.RequiresTLSMuxAuth {
		return nil
	}

	// Suppress local URLs only for nexus/TLS-mux proxied requests (remote access).
	// Identified by secureContextKey set in the secure loopback handler.
	// Internal HTTPS requests (r.TLS != nil from :443 listener) are still LAN requests
	// and should receive local URLs so the UI can offer new-tab fallback.
	// X-Forwarded-Proto is NOT trusted (spoofable by any client).
	if r.Context().Value(secureContextKeyInstance) != nil {
		return nil
	}

	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}

	url := fmt.Sprintf("%s://%s:%d", scheme, host, ep.PublicPort)
	return &url
}

// remoteBaseHostname returns the portal hostname from a remote.Status.
// Used by wiring code and event-driven cert orchestration.
func remoteBaseHostname(status *remote.Status) string {
	if status == nil || !status.Enabled {
		return ""
	}
	return remotePortalBase(status)
}

// remotePortalBase extracts the normalized base hostname from PortalHostname
// without gating on Enabled. Used for cert cleanup where we need the base
// even if remote access has been disabled.
func remotePortalBase(status *remote.Status) string {
	if status == nil {
		return ""
	}
	base := hostnamepkg.Normalize(status.PortalHostname)
	if base == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(base); err == nil {
		base = h
	}
	// Re-normalize after SplitHostPort: the first Normalize can't strip a
	// trailing dot when a port suffix is present ("example.com.:443" — the
	// trailing char is '3', not '.'), so SplitHostPort returns "example.com."
	// with the dot intact. Downstream suffix checks expect no trailing dot.
	return hostnamepkg.Normalize(base)
}

// contextAwareRemoteHost returns the remote hostname for the endpoint derived from
// the portal that matches the current request's Host header. Falls back to the first
// portal when no match is found (e.g., LAN access).
func (s *GinServer) contextAwareRemoteHost(c *gin.Context, ep services.ServiceEndpoint, portalHosts []string) string {
	if ep.DerivedHostLabel == "" || s.remoteResolver == nil {
		return ""
	}
	reqHost := canonicalHost(c.Request.Host)
	if portal := s.remoteResolver.PortalHostForRequest(reqHost); portal != "" {
		if h := services.RemoteServiceHostname(ep.DerivedHostLabel, portal); h != "" {
			return h
		}
	}
	// LAN access or unrecognized host — fall back to first portal
	return remoteHostForEndpoint(ep, portalHosts)
}

// remoteHostForEndpoint returns the first matching remote hostname for the given endpoint
// by checking all active portal hosts. Returns "" if no portal is active.
func remoteHostForEndpoint(ep services.ServiceEndpoint, portalHosts []string) string {
	for _, portal := range portalHosts {
		if h := services.RemoteServiceHostname(ep.DerivedHostLabel, portal); h != "" {
			return h
		}
	}
	return ""
}

// allRemoteHostsForEndpoint returns the remote hostname for every active portal.
func allRemoteHostsForEndpoint(ep services.ServiceEndpoint, portalHosts []string) []string {
	if ep.DerivedHostLabel == "" {
		return nil
	}
	var hosts []string
	for _, portal := range portalHosts {
		if h := services.RemoteServiceHostname(ep.DerivedHostLabel, portal); h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

func (s *GinServer) handleGinVersion(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"version": s.version,
		"service": "piccolod",
	})
}

func (s *GinServer) registerUnlockReloader(r unlockReloader) {
	if s == nil || r == nil {
		return
	}
	s.reloadersMu.Lock()
	s.unlockReloaders = append(s.unlockReloaders, r)
	s.reloadersMu.Unlock()
}

func (s *GinServer) reloadComponentsAfterUnlock(ctx context.Context) {
	if s == nil {
		return
	}

	// CA and HTTPS listener are initialized at Start() from network-bootstrap dir.
	// If pre-unlock init failed (e.g., directory not ready), retry now.
	if s.internalCA == nil {
		if err := s.ensureInternalCA(); err != nil {
			log.Printf("WARN: internal CA retry after unlock failed: %v", err)
		} else {
			s.refreshServerCertSANs()
			s.startInternalHTTPSListener()
			s.subscribeCertRefresh()
		}
	} else {
		// Refresh cert SANs after unlock in case mDNS hostnames changed.
		s.refreshServerCertSANs()
	}

	// Before Ready, hydrate only the durable golden metadata/index needed by
	// foreground exact reuse. Physical LVM discovery, settlement, scoped
	// golden/rootfs GC, and the workspace resize monitor start from the
	// post-Ready callback.
	if s.persistence != nil {
		if rootfs := s.persistence.Rootfs(); rootfs != nil {
			if err := rootfs.HydrateGoldenMetadata(ctx); err != nil {
				log.Printf("WARN: post-unlock golden metadata hydration: %v", err)
			}
		}
	}

	// Reap orphaned app-log subtrees before the app reloaders can create new
	// ones. Fail-closed inside: aborts without deleting
	// if the known-app set can't be loaded.
	if s.appManager != nil {
		if err := s.appManager.ReapOrphanAppLogs(context.Background()); err != nil {
			log.Printf("WARN: app-logs orphan reaper: %v", err)
		}
	}

	s.reloadersMu.RLock()
	reloaders := append([]unlockReloader(nil), s.unlockReloaders...)
	s.reloadersMu.RUnlock()
	for _, r := range reloaders {
		if r == nil {
			continue
		}
		if err := r.ReloadFromStorage(); err != nil {
			log.Printf("WARN: unlock reload failed: %v", err)
		}
	}
}

// subscribeCertRefresh watches for hostname/leadership changes to regenerate cert SANs.
// subscribeCertRefresh listens for TopicHostnamesChanged events (emitted by the
// mDNS NameRegistry after its hostname snapshot is updated) and regenerates the
// server TLS certificate with the current SAN list. This replaces the previous
// approach of subscribing to raw TopicServiceEndpointsChanged / TopicLeadershipRoleChanged
// events which raced with the mDNS debounce, causing stale SAN lists.
func (s *GinServer) subscribeCertRefresh() {
	if s.certRefreshUnsub != nil {
		s.certRefreshUnsub()
	}
	if s.events == nil || s.internalCA == nil {
		return
	}

	ch, unsub := s.events.SubscribeWithCancel(events.TopicHostnamesChanged, 4)
	refreshCh := make(chan struct{}, 1)
	done := make(chan struct{})
	s.certRefreshUnsub = func() {
		unsub()
		close(done)
	}
	trigger := func() {
		select {
		case refreshCh <- struct{}{}:
		default: // already pending
		}
	}
	go func() {
		for range ch {
			trigger()
		}
	}()
	go func() {
		for {
			select {
			case <-refreshCh:
				s.refreshServerCertSANs()
			case <-done:
				return
			}
		}
	}()
}

// ensureInternalCA initializes the internal CA from the network-bootstrap directory.
// The CA is stored outside the encrypted control volume so HTTPS is available pre-unlock.
// The network-bootstrap directory is always present on the root filesystem.
func (s *GinServer) ensureInternalCA() error {
	if s == nil {
		return nil
	}

	s.internalCAMu.Lock()
	defer s.internalCAMu.Unlock()

	// Already initialized
	if s.internalCA != nil {
		return nil
	}

	caDir := paths.CoreJoin("network-bootstrap")
	ca, err := pki.NewInternalCA(caDir)
	if err != nil {
		return fmt.Errorf("internal CA init: %w", err)
	}
	if err := ca.EnsureServerCertificate(); err != nil {
		return fmt.Errorf("ensure server cert: %w", err)
	}

	s.internalCA = ca
	if s.appManager != nil {
		s.appManager.SetInternalCAPath(ca.CertPath())
		if s.mdnsManager != nil {
			s.appManager.SetOIDCHostname(s.mdnsManager.SpecificHostname())
		}
	}

	log.Printf("INFO: internal CA initialized from %s", caDir)
	return nil
}

// handleCADownload serves the internal CA certificate for browser trust.
func (s *GinServer) handleCADownload(c *gin.Context) {
	s.internalCAMu.Lock()
	ca := s.internalCA
	s.internalCAMu.Unlock()
	if ca == nil {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="piccolo-ca.crt"`)
	c.Data(http.StatusOK, "application/x-x509-ca-cert", ca.CertPEM())
}

func (s *GinServer) refreshRemoteRuntime() {
	if s == nil || s.remoteManager == nil {
		return
	}
	status := s.remoteManager.Status()
	s.applyRemoteRuntimeFromStatusWithAliases(status, true)
}

func nexusAliasPublicationEligible(svcMgr *services.ServiceManager, alias nexusclient.AliasEntry) bool {
	if alias.HostLabel == nexusclient.PortalHostLabel {
		return true
	}
	if svcMgr == nil || strings.TrimSpace(alias.HostLabel) == "" {
		return false
	}
	_, routed := svcMgr.ResolveByHostLabelAnyPort(alias.HostLabel)
	return routed
}

func (s *GinServer) refreshRemotePortalRuntime() {
	if s == nil || s.remoteManager == nil {
		return
	}
	s.applyRemoteRuntimeFromStatusWithAliases(s.remoteManager.Status(), false)
}

func (s *GinServer) applyRemoteRuntimeFromStatus(status remote.Status) {
	s.applyRemoteRuntimeFromStatusWithAliases(status, true)
}

func (s *GinServer) applyRemoteRuntimeFromStatusWithAliases(status remote.Status, includeAppAliases bool) {
	if s == nil || s.tlsMux == nil {
		return
	}
	// Build alias map from status — shared between resolver and TlsMux.
	aliasMap := make(map[string]string, len(status.Aliases))
	for _, a := range status.Aliases {
		h := strings.TrimSuffix(strings.ToLower(a.Hostname), ".")
		if h == "" {
			continue
		}
		hostLabel := a.Listener
		if hostLabel == "" || hostLabel == "portal" {
			hostLabel = nexusclient.PortalHostLabel
		} else if !includeAppAliases {
			continue
		} else if s.serviceManager != nil {
			if _, routed := s.serviceManager.ResolveByHostLabelAnyPort(hostLabel); !routed {
				continue
			}
		}
		aliasMap[h] = hostLabel
	}

	if s.remoteResolver != nil {
		s.remoteResolver.UpdateAliases(aliasMap)
	}
	s.tlsMux.UpdateAliases(aliasMap)

	// Set self-hosted remote bases on resolver and TLS mux
	if status.Enabled && strings.TrimSpace(status.PortalHostname) != "" {
		portal := hostnamepkg.Normalize(status.PortalHostname)
		if s.remoteResolver != nil {
			s.remoteResolver.SetRemoteBases("self-hosted", []remoteBase{
				{source: "self-hosted", portalHost: portal, domain: portal},
			})
		}
		s.tlsMux.SetRemoteBases("self-hosted", []services.TlsMuxBase{
			{Source: "self-hosted", PortalHost: portal, Domain: portal},
		})
	} else {
		if s.remoteResolver != nil {
			s.remoteResolver.SetRemoteBases("self-hosted", nil)
		}
		s.tlsMux.SetRemoteBases("self-hosted", nil)
	}

	s.recomputeFrameAncestors()

	// RFC 20260114: remote base is the portal hostname apex; app hosts are <label>.<base>.
	s.tlsMux.UpdateConfig(status.PortalHostname, status.PortalHostname, s.resolvePortalPort())
	if status.Enabled && strings.TrimSpace(status.PortalHostname) != "" {
		if port, err := s.tlsMux.Start(); err == nil {
			if s.remoteResolver != nil {
				s.remoteResolver.SetTlsMuxPort(port)
			}
		} else {
			log.Printf("WARN: TLS mux start failed: %v", err)
		}
	} else {
		// Only stop TLS mux if no other remote source needs it (e.g., namek-only setups).
		hasOtherBases := len(s.portalHosts()) > 0
		if !hasOtherBases {
			s.tlsMux.Stop()
			if s.remoteResolver != nil {
				s.remoteResolver.SetTlsMuxPort(0)
			}
		}
	}
}

// clearNamekState tears down namek adapter and clears all namek routing/cert/domain state.
// Safe to call when namek is not ready or has no endpoints.
func (s *GinServer) clearNamekState(rm *remote.Manager) {
	s.stopNamekAdapter()

	// Cancel in-flight reconciliation and clear domain state
	s.namekMu.Lock()
	if s.namekReconcileStop != nil {
		s.namekReconcileStop()
		s.namekReconcileStop = nil
	}
	s.namekDomains = nil
	s.namekMu.Unlock()
	if rm != nil {
		rm.ClearRelayState("piccolo-namek")
		rm.UnregisterOrchClient("namek")
	}
	if s.remoteResolver != nil {
		s.remoteResolver.SetRemoteBases("namek", nil)
	}
	if s.tlsMux != nil {
		s.tlsMux.SetRemoteBases("namek", nil)
		selfHostedActive := false
		if rm != nil {
			st := rm.Status()
			selfHostedActive = st.Enabled && strings.TrimSpace(st.PortalHostname) != ""
		}
		if !selfHostedActive {
			s.tlsMux.Stop()
			if s.remoteResolver != nil {
				s.remoteResolver.SetTlsMuxPort(0)
			}
		}
	}
	if s.certProvider != nil {
		s.certProvider.SetPortalMappings("namek", nil)
	}
	s.recomputeFrameAncestors()
}

// applyNamekState consolidates namek adapter lifecycle, routing, cert mappings, and cert
// issuance into a single method. Called when identity state changes.
// applyNamekState must only be called from the identity event subscriber goroutine.
// Concurrent calls would race on adapter lifecycle (namekLastKey, namekAdapterCancel).
func (s *GinServer) applyNamekState(networkRestartReasons ...network.NetworkTransitionReason) {
	if s == nil || s.identityService == nil || s.namekStopped.Load() {
		return
	}
	svc := s.identityService
	rm := s.remoteManager
	ready := svc.IsEnrolled() && svc.IsEnabled() && !svc.IsSuspended()

	if !ready {
		s.clearNamekState(rm)
		return
	}

	idCfg := svc.DeviceConfig()
	if len(idCfg.NexusEndpoints) == 0 {
		log.Printf("INFO: server: namek enrolled but no nexus endpoints available")
		s.clearNamekState(rm)
		return
	}

	// Re-register orchClient (may have been unregistered on a prior !ready transition).
	// Reuse the init-time instance to preserve in-flight ACME challenge state.
	if rm != nil && s.namekACME != nil {
		rm.RegisterOrchClient("namek", s.namekACME)
	}

	// --- Adapter lifecycle ---
	// Use ResolvedEndpoints() for dedup/trim so whitespace-variant duplicates
	// from the identity service don't trigger unnecessary adapter restarts.
	endpoints := (nexusclient.Config{Endpoints: idCfg.NexusEndpoints}).ResolvedEndpoints()
	slugHostname := idCfg.Hostname
	customFQDN := idCfg.CustomFQDN()
	hasCustomHostname := customFQDN != "" && customFQDN != slugHostname

	// Build change-detection key from sorted endpoints + hostname fields.
	sortedEPs := make([]string, len(endpoints))
	copy(sortedEPs, endpoints)
	sort.Strings(sortedEPs)
	var keyBuilder strings.Builder
	for _, ep := range sortedEPs {
		keyBuilder.WriteString(ep)
		keyBuilder.WriteByte('\x00')
	}
	keyBuilder.WriteString(slugHostname)
	keyBuilder.WriteByte('\x00')
	keyBuilder.WriteString(idCfg.CustomHostname)
	key := keyBuilder.String()

	s.namekMu.Lock()
	changed := key != s.namekLastKey
	cancel := s.namekAdapterCancel
	adapter := s.namekAdapter
	s.namekMu.Unlock()
	forceNetworkRestart := len(networkRestartReasons) > 0
	if forceNetworkRestart {
		// The Namek token provider is separate from the Nexus adapter. Replace
		// its HTTP pool first so the restarted adapter cannot reuse an HTTP/2
		// connection bound to the previous egress interface.
		svc.ResetNamekClientForNetworkTransition()
	}

	if adapter != nil {
		if !changed && cancel != nil && !forceNetworkRestart {
			// Adapter running with identical config — skip restart, but still update routing/certs below
		} else {
			adapterCfg := nexusclient.Config{
				Endpoints:      endpoints,
				PortalHostname: slugHostname,
			}
			// When a custom hostname is active, keep the slug as primary and add
			// the custom hostname as an alias so buildHostnameList() registers both
			// [slug, *.slug, custom, *.custom] with the relay.
			if hasCustomHostname {
				adapterCfg.Aliases = append(adapterCfg.Aliases, nexusclient.AliasEntry{
					Hostname:  customFQDN,
					HostLabel: nexusclient.PortalHostLabel,
				})
			}
			if err := adapter.Configure(adapterCfg); err != nil {
				log.Printf("WARN: server: configure namek adapter: %v", err)
			}

			if cancel != nil {
				s.stopNamekAdapter() // resets namekLastKey to ""
			}

			// Set namekLastKey AFTER stop (which resets it) to avoid restart-on-every-event.
			s.namekMu.Lock()
			s.namekLastKey = key
			s.namekMu.Unlock()

			ctx, newCancel := context.WithCancel(context.Background())
			s.namekMu.Lock()
			s.namekAdapterCancel = newCancel
			s.namekMu.Unlock()

			go func(startedKey string) {
				if err := adapter.Start(ctx); err != nil {
					if !errors.Is(err, context.Canceled) {
						log.Printf("WARN: server: namek adapter exited: %v", err)
					}
					// Only clear the key if it still matches — a newer applyNamekState
					// may have already set a different key.
					s.namekMu.Lock()
					if s.namekLastKey == startedKey {
						s.namekLastKey = ""
					}
					s.namekMu.Unlock()
				}
			}(key)
			if forceNetworkRestart {
				log.Printf("INFO: server: namek adapter restarted (network transition: %s)", networkTransitionReasonString(networkRestartReasons))
			} else {
				log.Printf("INFO: server: namek adapter started (endpoints=%d, slug=%s, custom=%s)", len(endpoints), slugHostname, customFQDN)
			}
		}
	}

	// --- Routing (resolver + TLS mux) ---
	// The slug hostname is always routable (canonical enrollment identity with
	// persistent DNS). The custom hostname is additive when set.
	var resolverBases []remoteBase
	var muxBases []services.TlsMuxBase
	if slugHostname != "" {
		resolverBases = append(resolverBases, remoteBase{
			source: "namek", portalHost: slugHostname, domain: slugHostname,
		})
		muxBases = append(muxBases, services.TlsMuxBase{
			Source: "namek", PortalHost: slugHostname, Domain: slugHostname,
		})
	}
	if hasCustomHostname {
		resolverBases = append(resolverBases, remoteBase{
			source: "namek", portalHost: customFQDN, domain: customFQDN,
		})
		muxBases = append(muxBases, services.TlsMuxBase{
			Source: "namek", PortalHost: customFQDN, Domain: customFQDN,
		})
	}

	if s.remoteResolver != nil {
		s.remoteResolver.SetRemoteBases("namek", resolverBases)
	}
	if s.tlsMux != nil {
		s.tlsMux.SetRemoteBases("namek", muxBases)
		if len(muxBases) > 0 {
			if port, err := s.tlsMux.Start(); err == nil {
				if s.remoteResolver != nil {
					s.remoteResolver.SetTlsMuxPort(port)
				}
			} else {
				log.Printf("WARN: TLS mux start for namek failed: %v", err)
			}
		}
	}

	s.recomputeFrameAncestors()

	// --- Cert provider portal mappings ---
	// Portal mappings point bare hostnames to the wildcard cert (which includes
	// the bare domain in its SANs). This is necessary because GetCertificate's
	// wildcard fallback splits on the first dot — e.g., slug.example.com would
	// try *.example.com, not *.slug.example.com.
	if s.certProvider != nil {
		var mappings []services.PortalCertMapping
		if slugHostname != "" {
			mappings = append(mappings, services.PortalCertMapping{
				Hostname: normalizeHostname(slugHostname),
				CertName: "*." + normalizeHostname(slugHostname),
			})
		}
		if hasCustomHostname {
			mappings = append(mappings, services.PortalCertMapping{
				Hostname: normalizeHostname(customFQDN),
				CertName: "*." + normalizeHostname(customFQDN),
			})
		}
		s.certProvider.SetPortalMappings("namek", mappings)
	}

	// --- Stale custom cert cleanup ---
	// Remove orphaned custom cert entries BEFORE requeueing, so
	// RequeueOutstandingIssuances doesn't re-queue stale jobs.
	if !hasCustomHostname && rm != nil {
		rm.RemoveCertificateByID("namek-custom-wildcard")
	}

	// --- Cert issuance ---
	if rm != nil && slugHostname != "" {
		// Set ACME contact email from namek identity before any issuance.
		// Uses slug@baseDomain (e.g., hngjr00yn8qk8h2b55y1@piccolospace.com).
		if email := remote.DeriveNamekACMEEmail(slugHostname, idCfg.BaseDomain); email != "" {
			rm.SetACMEEmail(email)
		}

		// Requeue persisted certs that may have been skipped before orchClient was registered
		// (e.g., namek per-host certs or certs in error/pending from a prior boot).
		// Must run BEFORE explicit enqueue to avoid double-queueing the wildcard certs.
		rm.RequeueOutstandingIssuances()

		certDir := paths.CoreJoin("network-bootstrap", "remote", "certs")
		// Slug wildcard cert (covers both *.slug.example.com and slug.example.com)
		slugWildcard := "*." + slugHostname
		rm.EnqueueCertIssuance(remote.CertIssuanceRequest{
			ID: "namek-wildcard", Source: "namek", Solver: "dns-01",
			CertDir: certDir, CommonName: slugWildcard, Domains: []string{slugWildcard, slugHostname},
		})
		// Custom hostname wildcard cert (separate ID to avoid overwriting slug cert)
		if hasCustomHostname {
			customWildcard := "*." + customFQDN
			rm.EnqueueCertIssuance(remote.CertIssuanceRequest{
				ID: "namek-custom-wildcard", Source: "namek", Solver: "dns-01",
				CertDir: certDir, CommonName: customWildcard, Domains: []string{customWildcard, customFQDN},
			})
		}
	}

	// --- Namek domain state rebuild ---
	// Cancel any in-flight reconciliation from a prior applyNamekState() call.
	s.namekMu.Lock()
	if s.namekReconcileStop != nil {
		s.namekReconcileStop()
	}
	reconcileCtx, reconcileCancel := context.WithCancel(context.Background())
	s.namekReconcileStop = reconcileCancel
	s.namekMu.Unlock()

	// Rebuild domain map and reconcile in the background.
	// All namek domain changes originate from this device (1:1 model).
	// When multi-device accounts are implemented, periodic sync will be needed.
	go s.rebuildNamekDomains(reconcileCtx)
}

func (s *GinServer) namekNetworkTransitionExpectedActive() bool {
	if s == nil || s.identityService == nil || s.namekStopped.Load() {
		return false
	}
	svc := s.identityService
	return svc.IsEnrolled() && svc.IsEnabled() && !svc.IsSuspended() && len(svc.DeviceConfig().NexusEndpoints) > 0
}

// stopNamekAdapter cancels the namek adapter context and stops the adapter.
func (s *GinServer) stopNamekAdapter() {
	s.namekMu.Lock()
	cancel := s.namekAdapterCancel
	adapter := s.namekAdapter
	s.namekAdapterCancel = nil
	s.namekLastKey = ""
	s.namekMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if adapter != nil {
		if err := adapter.Stop(context.Background()); err != nil {
			log.Printf("WARN: server: stopping namek adapter: %v", err)
		}
	}
	if s.remoteManager != nil {
		s.remoteManager.ClearRelayState(namekRelayName)
	}
}

// portalHosts returns the current list of active portal hostnames from the resolver.
// Returns nil when remoteResolver is not configured. Safe for concurrent use.
func (s *GinServer) portalHosts() []string {
	if s.remoteResolver != nil {
		return s.remoteResolver.PortalHosts()
	}
	return nil
}

// recomputeFrameAncestors rebuilds the CSP frame-ancestors list from all active
// remote portals, then pushes it to the proxy manager. Source-agnostic: uses the
// resolver as the single source of truth for active portal hostnames.
func (s *GinServer) recomputeFrameAncestors() {
	if s.serviceManager == nil {
		return
	}
	s.serviceManager.ProxyManager().SetAllowedAncestors(s.portalHosts())
}

func (s *GinServer) observeLockState(bus *events.Bus) {
	if bus == nil || s.healthTracker == nil {
		return
	}
	ch, cancel := bus.SubscribeWithCancel(events.TopicLockStateChanged, 8)
	s.busUnsubs = append(s.busUnsubs, cancel)
	go func() {
		for evt := range ch {
			payload, ok := evt.Payload.(events.LockStateChanged)
			if !ok {
				continue
			}
			if payload.Locked {
				s.healthTracker.Setf("persistence", health.LevelWarn, "control store locked")
				s.healthTracker.Setf("app-manager", health.LevelWarn, "app manager gated by lock state")
				if s.decryptedEvents != nil {
					s.decryptedEvents.Publish(evt)
				}
			} else {
				// Persistence unlock is an intermediate observation. Only the
				// complete-unlock coordinator may release decrypted owners.
				s.healthTracker.Setf("persistence", health.LevelWarn, "control store unlocked; recovery finalizing")
			}
		}
	}()
}

func (s *GinServer) observeLeadership(bus *events.Bus) {
	if bus == nil || s.healthTracker == nil {
		return
	}
	ch, cancel := bus.SubscribeWithCancel(events.TopicLeadershipRoleChanged, 8)
	s.busUnsubs = append(s.busUnsubs, cancel)
	go func() {
		for evt := range ch {
			payload, ok := evt.Payload.(events.LeadershipChanged)
			if !ok {
				continue
			}
			if s.decryptedEvents != nil {
				s.decryptedEvents.Publish(evt)
			}
			if payload.Resource != cluster.ResourceKernel {
				continue
			}
			// Standby (follower) is not a degraded state for the control plane in single-node context.
			// Reflect role in the message but keep LevelOK.
			if s.routeManager != nil {
				mode := router.ModeLocal
				if payload.Role == cluster.RoleFollower {
					mode = router.ModeTunnel
				}
				s.routeManager.RegisterKernelRoute(mode, "")
			}
			switch payload.Role {
			case cluster.RoleLeader:
				s.healthTracker.Setf("service-manager", health.LevelOK, "service manager role=leader")
			case cluster.RoleFollower:
				s.healthTracker.Setf("service-manager", health.LevelOK, "service manager role=follower (standby)")
			}
		}
	}()
}

func (s *GinServer) observeRemoteConfig(bus *events.Bus) {
	if bus == nil {
		return
	}
	ch, cancel := bus.SubscribeWithCancel(events.TopicRemoteConfigChanged, 8)
	s.busUnsubs = append(s.busUnsubs, cancel)
	go func() {
		for evt := range ch {
			status, ok := evt.Payload.(remote.Status)
			if !ok {
				continue
			}
			s.applyRemoteRuntimeFromStatus(status)
		}
	}()
}

// portClaimsDebounceDelay is the trailing-edge debounce window for port claim
// refreshes, coalescing rapid endpoint changes into a single adapter restart.
const portClaimsDebounceDelay = 300 * time.Millisecond

// observeRemotePortClaims subscribes to endpoint changes and refreshes port
// claim mappings on the remote adapter. This fixes the boot race where
// RestoreServices hasn't populated claims yet when the adapter first starts,
// and ensures runtime app install/start/stop propagates claims to the relay.
func (s *GinServer) observeRemotePortClaims(bus *events.Bus) {
	if bus == nil || s.remoteManager == nil {
		return
	}
	ch, cancel := bus.SubscribeWithCancel(events.TopicServiceEndpointsChanged, 16)
	s.busUnsubs = append(s.busUnsubs, cancel)
	go func() {
		var debounceTimer *time.Timer
		var mu sync.Mutex
		for evt := range ch {
			change, ok := evt.Payload.(events.ServiceEndpointsChanged)
			immediateRemoval := ok && (len(change.Removed) > 0 || len(change.Deactivated) > 0)
			mu.Lock()
			if debounceTimer != nil {
				debounceTimer.Stop()
				debounceTimer = nil
			}
			if immediateRemoval {
				mu.Unlock()
				// Removals fail closed immediately; the debounce applies only to
				// additions, where delaying advertisement is safe.
				s.refreshRemoteRuntime()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				if err := s.remoteManager.RefreshPortClaimsContext(ctx); err != nil {
					log.Printf("WARN: immediate remote publication withdrawal: %v", err)
				}
				cancel()
				continue
			}
			debounceTimer = time.AfterFunc(portClaimsDebounceDelay, func() {
				s.remoteManager.RefreshPortClaims()
				// App aliases become externally visible only after their local
				// endpoint exists; endpoint changes re-evaluate that proof.
				s.refreshRemoteRuntime()
			})
			mu.Unlock()
		}
		// Channel closed — clean up any pending timer.
		mu.Lock()
		if debounceTimer != nil {
			debounceTimer.Stop()
		}
		mu.Unlock()
	}()
}

// observeRemoteCertQueuing subscribes to endpoint, remote config, and identity
// changes to queue per-host certificate issuance for HTTP-01 portals. This
// ensures certs are created for endpoints added at startup (RestoreFromPodman),
// after remote is reconfigured, or when identity state changes.
func (s *GinServer) observeRemoteCertQueuing(bus *events.Bus) {
	if bus == nil {
		return
	}
	endpointsCh, cancelEndpoints := bus.SubscribeWithCancel(events.TopicServiceEndpointsChanged, 16)
	remoteCfgCh, cancelRemoteCfg := bus.SubscribeWithCancel(events.TopicRemoteConfigChanged, 16)
	identityCh, cancelIdentity := bus.SubscribeWithCancel(events.TopicIdentityChanged, 16)
	s.busUnsubs = append(s.busUnsubs, cancelEndpoints, cancelRemoteCfg, cancelIdentity)

	// Endpoints added: queue per-host certs for added endpoints only.
	go func() {
		for evt := range endpointsCh {
			payload, ok := evt.Payload.(events.ServiceEndpointsChanged)
			if !ok {
				continue
			}
			rm := s.remoteManager
			if rm == nil {
				continue
			}
			// Queue certs for newly added endpoints (HTTP-01 portals only).
			entries := s.portalCertEntries()
			for _, entry := range entries {
				for _, ep := range payload.Added {
					if ep.DerivedHostLabel == "" || ep.Flow == api.FlowTLS {
						continue // flow:tls apps manage their own certificates (RFC 20260316)
					}
					host := services.RemoteServiceHostname(ep.DerivedHostLabel, entry.Hostname)
					if host == "" {
						continue
					}
					rm.EnqueueCertIssuance(remote.CertIssuanceRequest{
						ID: "host:" + host, Source: entry.Source,
						Solver: entry.Solver, CertDir: entry.CertDir,
						Domains: []string{host}, CommonName: host,
					})
				}
			}

			// Remove certs for permanently removed endpoints.
			// Derive base from PortalHostname directly (not gating on Enabled)
			// so cleanup works even if remote is disabled at removal time.
			if len(payload.Removed) > 0 {
				status := rm.Status()
				base := remotePortalBase(&status)
				if base != "" {
					for _, ep := range payload.Removed {
						if ep.DerivedHostLabel == "" {
							continue
						}
						rm.RemoveHostnameCertificate(ep.DerivedHostLabel + "." + base)
					}
				}
				// Also clean up per-app certs for portal-targeted alias hostnames.
				// App-specific aliases are flat and have no subdomain certs.
				for _, a := range rm.ListAliases() {
					if a.Listener != "" && a.Listener != nexusclient.PortalHostLabel {
						continue
					}
					aliasBase := normalizeHostname(a.Hostname)
					if aliasBase == "" {
						continue
					}
					for _, ep := range payload.Removed {
						if ep.DerivedHostLabel == "" {
							continue
						}
						rm.RemoveHostnameCertificate(ep.DerivedHostLabel + "." + aliasBase)
					}
				}
			}
		}
	}()

	// Remote config or identity changed: re-queue all endpoint certs.
	go func() {
		for range remoteCfgCh {
			s.queueAllEndpointCerts()
		}
	}()
	go func() {
		for range identityCh {
			s.queueAllEndpointCerts()
		}
	}()
}

// queueAllEndpointCerts queues per-host certs for all active HTTP-01 portals
// and all registered endpoints.
func (s *GinServer) queueAllEndpointCerts() {
	rm := s.remoteManager
	sm := s.serviceManager
	if rm == nil || sm == nil {
		return
	}
	entries := s.portalCertEntries()
	if len(entries) == 0 {
		return
	}
	endpoints := sm.GetAll()
	for _, entry := range entries {
		for _, ep := range endpoints {
			if ep.DerivedHostLabel == "" || ep.Flow == api.FlowTLS {
				continue // flow:tls apps manage their own certificates (RFC 20260316)
			}
			host := services.RemoteServiceHostname(ep.DerivedHostLabel, entry.Hostname)
			if host == "" {
				continue
			}
			rm.EnqueueCertIssuance(remote.CertIssuanceRequest{
				ID: "host:" + host, Source: entry.Source,
				Solver: entry.Solver, CertDir: entry.CertDir,
				Domains: []string{host}, CommonName: host,
			})
		}
	}
}

// observeProxyOIDCClients auto-registers proxy OIDC clients for apps whose
// listeners require authentication (RFC 20260122 §5.3).
//
// Subscribes to two topics:
// - TopicAppStatusChanged ("installed"): fires after StoreApp, covers new installs.
// - TopicServiceEndpointsChanged (added): covers RestoreFromPodman on reboot and
// any future path that adds endpoints.
//
// Note: cleanup of proxy OIDC clients on uninstall is handled separately in
// handleGinAppUninstall (via DeleteClientsByAppID). Update-listeners uses an
// explicit handler-level call because no post-persist event exists for that path.
func (s *GinServer) observeProxyOIDCClients(bus *events.Bus) {
	if bus == nil {
		return
	}
	appStatusCh, cancelAppStatus := bus.SubscribeWithCancel(events.TopicAppStatusChanged, 16)
	endpointsCh, cancelOIDCEndpoints := bus.SubscribeWithCancel(events.TopicServiceEndpointsChanged, 16)
	s.busUnsubs = append(s.busUnsubs, cancelAppStatus, cancelOIDCEndpoints)

	tryRegister := func(appName string) {
		ctx := context.Background()
		appInst, err := s.appManager.Get(ctx, appName)
		if err != nil || appInst.Definition == nil {
			return
		}
		if !s.requiresProxyOIDCClient(appInst.Definition) {
			return
		}
		if err := s.registerProxyOIDCClient(ctx, appName); err != nil {
			// errOIDCManagerUnavailable means control store is still locked (expected during boot);
			// RestoreServices will re-emit endpoint events after unlock.
			if !errors.Is(err, errOIDCManagerUnavailable) {
				log.Printf("WARN: auto-register proxy OIDC client for %s: %v", appName, err)
			}
		}
	}

	go func() {
		for evt := range appStatusCh {
			payload, ok := evt.Payload.(events.AppStatusChangedEvent)
			if !ok || payload.Status != "installed" {
				continue
			}
			tryRegister(payload.App)
		}
	}()
	go func() {
		for evt := range endpointsCh {
			payload, ok := evt.Payload.(events.ServiceEndpointsChanged)
			if !ok || len(payload.Added) == 0 {
				continue
			}
			tryRegister(payload.App)
		}
	}()
}

// requiresProxyOIDCClient checks if an app requires a proxy OIDC client per RFC 20260122 §5.3.
// Proxy clients are needed for apps whose listeners use "headers" or "protected" auth strategies.
// Per RFC 20260122 §4.1.1: auth omitted or empty rules → all paths default to "protected".
func (s *GinServer) requiresProxyOIDCClient(appDef *api.AppDefinition) bool {
	if appDef == nil {
		return false
	}
	for _, listener := range appDef.Listeners {
		if listener.Auth == nil || len(listener.Auth.Rules) == 0 {
			return true
		}
		for _, rule := range listener.Auth.Rules {
			strategy := rule.Strategy
			if strategy == "" {
				strategy = "public"
			}
			if strategy == "headers" || strategy == "protected" {
				return true
			}
		}
	}
	return false
}

// errOIDCManagerUnavailable is returned when the OIDC client manager cannot be
// obtained (e.g. control store still locked during boot).
var errOIDCManagerUnavailable = errors.New("OIDC client manager unavailable")

const oidcConvergenceTimeout = 10 * time.Second

// oidcConvergenceContext gives post-mutation OIDC work a fresh finite budget
// after the main app operation has committed. It remains server-owned so
// shutdown can cancel it, and it preserves task correlation when present.
func (s *GinServer) oidcConvergenceContext(operationCtx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(s.serverContext(), oidcConvergenceTimeout)
	if taskID := app.TaskIDFromContext(operationCtx); taskID != "" {
		ctx = app.WithTaskID(ctx, taskID)
	}
	return ctx, cancel
}

// deleteProxyOIDCClient removes the proxy OIDC client for an app if one exists.
// Used when listener auth rules change such that a proxy client is no longer needed.
func (s *GinServer) deleteProxyOIDCClient(ctx context.Context, appName string) error {
	clientMgr := s.getOIDCClientManager()
	if clientMgr == nil {
		return errOIDCManagerUnavailable
	}
	client, err := clientMgr.GetProxyClientByAppName(ctx, appName)
	if err != nil {
		if errors.Is(err, persistence.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("look up proxy client for %s: %w", appName, err)
	}
	if err := clientMgr.DeleteClient(ctx, client.ID); err != nil {
		return fmt.Errorf("delete proxy client for %s: %w", appName, err)
	}
	log.Printf("INFO: deleted proxy OIDC client for app %s (auth no longer required)", appName)
	return nil
}

// registerProxyOIDCClient registers a proxy OIDC client for an app per RFC 20260122 §5.3.
func (s *GinServer) registerProxyOIDCClient(ctx context.Context, appName string) error {
	clientMgr := s.getOIDCClientManager()
	if clientMgr == nil {
		return errOIDCManagerUnavailable
	}

	_, err := clientMgr.GetProxyClientByAppName(ctx, appName)
	if err == nil {
		return nil
	}

	_, _, err = clientMgr.RegisterProxyClient(ctx, appName)
	if err != nil {
		return fmt.Errorf("register proxy client: %w", err)
	}

	log.Printf("INFO: registered proxy OIDC client for app %s", appName)
	return nil
}

func (s *GinServer) handleGinReadinessCheck(c *gin.Context) {
	if s.healthTracker == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"ready":      false,
			"status":     "unknown",
			"components": []gin.H{},
		})
		return
	}
	required := []string{"persistence", "app-manager", "service-manager"}
	ready, bootHealthy, overall, snapshot := s.healthTracker.EvaluateReadiness(required...)
	payload := gin.H{
		"ready":      ready,
		"status":     overall.String(),
		"components": flattenHealth(snapshot),
	}
	if !bootHealthy {
		c.JSON(http.StatusServiceUnavailable, payload)
		return
	}
	c.JSON(http.StatusOK, payload)
}

func (s *GinServer) handleHealthLive(c *gin.Context) {
	overall := "unknown"
	if s.healthTracker != nil {
		overall = s.healthTracker.Overall().String()
	}
	c.JSON(http.StatusOK, gin.H{"status": overall})
}

func (s *GinServer) handleHealthDetail(c *gin.Context) {
	if s.healthTracker == nil {
		c.JSON(http.StatusOK, gin.H{"overall": "unknown", "components": []gin.H{}})
		return
	}
	snapshot := s.healthTracker.Snapshot()
	c.JSON(http.StatusOK, gin.H{
		"overall":    s.healthTracker.Overall().String(),
		"components": flattenHealth(snapshot),
	})
}

func flattenHealth(snapshot map[string]health.Status) []gin.H {
	components := make([]gin.H, 0, len(snapshot))
	for name, st := range snapshot {
		components = append(components, gin.H{
			"name":       name,
			"level":      st.Level.String(),
			"message":    st.Message,
			"details":    st.Details,
			"updated_at": st.UpdatedAt,
		})
	}
	return components
}

func (s *GinServer) initSecureLoopback() error {
	if s == nil {
		return nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	s.secureListener = ln
	if addr, ok := ln.Addr().(*net.TCPAddr); ok {
		s.securePort.Store(int32(addr.Port))
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), secureContextKeyInstance, true)
		s.router.ServeHTTP(w, r.WithContext(ctx))
	})
	s.secureSrv = &http.Server{
		Handler: handler,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			// Look up the Nexus-relayed client IP from the connection hint.
			// The TLS mux re-registers hints for the secure loopback port
			// after TLS termination, carrying the original client IP.
			//
			// Race: on loopback, the kernel completes the TCP handshake and
			// the server's Accept() returns before the client's DialTimeout()
			// returns to user code. ConnContext therefore can execute before
			// the TLS mux calls RegisterProxyHint. Retry briefly — the hint
			// arrives within microseconds once the TLS mux goroutine runs.
			if addr, ok := c.RemoteAddr().(*net.TCPAddr); ok && s.serviceManager != nil {
				port := int(s.securePort.Load())
				var clientIP string
				var found bool
				for attempt := 0; attempt < middleware.HintRetryAttempts; attempt++ {
					clientIP, found = s.serviceManager.ConsumePortalHint(port, addr.Port)
					if found {
						break
					}
					time.Sleep(middleware.HintRetryInterval)
				}
				if found && clientIP != "" {
					ctx = context.WithValue(ctx, relayClientIPKeyInstance, clientIP)
				} else if !found {
					log.Printf("WARN: secure loopback: relay client IP hint not found for port %d (exhausted retries)", addr.Port)
				}
			}
			return ctx
		},
		ReadTimeout:    30 * time.Second,
		WriteTimeout:   60 * time.Second,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: 64 << 10,
		ErrorLog:       newFilteredErrorLogger(),
	}
	return nil
}

func (s *GinServer) startSecureLoopback() {
	if s == nil || s.secureSrv == nil || s.secureListener == nil {
		return
	}
	go func() {
		if err := s.secureSrv.Serve(s.secureListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("WARN: secure loopback server stopped: %v", err)
		}
	}()
	log.Printf("INFO: Secure loopback portal listening on 127.0.0.1:%d", s.securePort.Load())
}

func (s *GinServer) stopSecureLoopback(ctx context.Context) {
	if s == nil || s.secureSrv == nil {
		return
	}
	if err := s.secureSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("WARN: secure loopback shutdown failed: %v", err)
	}
	s.secureSrv = nil
	s.secureListener = nil
	s.securePort.Store(0)
}

func (s *GinServer) startInternalHTTPSListener() {
	if s == nil || s.internalCA == nil {
		return
	}

	// Bind to all interfaces (0.0.0.0) instead of localhost only.
	// RFC specifies 127.0.0.1:443, but containers access via host-gateway IP
	// (e.g., 10.88.0.1 via --add-host piccolo.local:host-gateway), not localhost.
	// Security relies on:
	// 1. Internal CA - only piccolo's CA can issue valid certs
	// 2. TLS verification - clients must verify cert is from internal CA
	// 3. OIDC spec endpoints - no sensitive data beyond standard OIDC claims
	// Preload cert into cache before starting listener to fail fast on missing/corrupt certs
	if _, err := s.reloadServerCertFromDisk(); err != nil {
		log.Printf("ERROR: cannot start HTTPS listener: failed to load server cert: %v", err)
		return
	}

	addr := "0.0.0.0:443"
	tlsCfg := &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return s.loadServerCert()
		},
		MinVersion: tls.VersionTLS12,
	}
	s.internalSrv = &http.Server{
		Addr:              addr,
		Handler:           s.router,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          newFilteredErrorLogger(),
	}

	go func() {
		log.Printf("INFO: Starting Internal HTTPS Listener on %s (LAN + back-channel)", addr)
		// Empty cert/key paths: GetCertificate handles loading from disk
		if err := s.internalSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("ERROR: Internal HTTPS Listener failed: %v", err)
		}
	}()
}

func (s *GinServer) loadServerCert() (*tls.Certificate, error) {
	s.cachedCertMu.RLock()
	cert := s.cachedCert
	s.cachedCertMu.RUnlock()
	if cert != nil {
		return cert, nil
	}
	// Fallback: load from disk (initial handshake before cache is populated)
	return s.reloadServerCertFromDisk()
}

func (s *GinServer) reloadServerCertFromDisk() (*tls.Certificate, error) {
	if s.internalCA == nil {
		return nil, fmt.Errorf("internal CA not initialized")
	}
	certPath := s.internalCA.ServerCertPath()
	keyPath := s.internalCA.ServerKeyPath()
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	s.cachedCertMu.Lock()
	s.cachedCert = &cert
	s.cachedCertMu.Unlock()
	return &cert, nil
}

func (s *GinServer) refreshServerCertSANs() {
	if s.internalCA == nil || s.mdnsManager == nil {
		return
	}
	hostnames := s.mdnsManager.TLSHostnames()
	if len(hostnames) == 0 {
		return
	}
	changed, err := s.internalCA.EnsureServerCertificateForHosts(hostnames)
	if err != nil {
		log.Printf("WARN: cert SAN refresh: %v", err)
		return
	}
	if changed {
		log.Printf("INFO: server certificate regenerated with SANs: %v", hostnames)
		// Atomically reload the new cert into memory cache
		if _, err := s.reloadServerCertFromDisk(); err != nil {
			log.Printf("WARN: failed to reload cert into cache: %v", err)
		}
	}
}

func (s *GinServer) stopInternalHTTPSListener(ctx context.Context) {
	if s == nil || s.internalSrv == nil {
		return
	}
	if err := s.internalSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("WARN: Internal HTTPS listener shutdown failed: %v", err)
	}
	s.internalSrv = nil
}

func (s *GinServer) httpsRedirectMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s == nil || s.remoteResolver == nil {
			c.Next()
			return
		}
		if strings.HasPrefix(c.Request.URL.Path, "/.well-known/acme-challenge/") {
			c.Next()
			return
		}
		host := canonicalHost(c.Request.Host)
		if host == "" {
			c.Next()
			return
		}
		// Local development and mDNS names (e.g., piccolo.local) should remain HTTP even
		// if the remote resolver is configured with a matching TLD.
		if strings.HasSuffix(host, ".local") || host == "localhost" || host == "127.0.0.1" {
			c.Next()
			return
		}
		if net.ParseIP(host) != nil {
			c.Next()
			return
		}
		if !s.remoteResolver.IsRemoteHostname(host) {
			c.Next()
			return
		}
		if s.isSecureRequest(c.Request) {
			c.Next()
			return
		}
		target := "https://" + host + c.Request.URL.RequestURI()
		c.Redirect(http.StatusTemporaryRedirect, target)
		c.Abort()
	}
}

// isRemoteSecureRequest returns true only for requests arriving through the
// nexus/remote TLS path (secureContextKey). Internal HTTPS (LAN :443) is NOT
// included because those requests should not receive remote-only headers such
// as HSTS.
//
// X-Forwarded-Proto is NOT trusted here — the TLS mux terminates TLS and
// forwards cleartext HTTP via io.Copy without injecting HTTP headers. Remote
// portal traffic goes through the secure loopback which sets
// secureContextKeyInstance. Trusting X-Forwarded-Proto would let any LAN
// client spoof a remote-secure context.
func (s *GinServer) isRemoteSecureRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	return r.Context().Value(secureContextKeyInstance) != nil
}

// isSecureRequest returns true for requests that arrived over a secure channel:
// direct TLS (:443) or the TLS mux secure loopback (secureContextKey).
//
// X-Forwarded-Proto is NOT trusted — the TLS mux terminates TLS and forwards
// cleartext HTTP via io.Copy without injecting HTTP headers. All legitimate
// secure paths are covered by r.TLS (LAN HTTPS) and secureContextKeyInstance
// (TLS mux → secure loopback). Trusting the header would let any client
// bypass the HTTPS redirect.
func (s *GinServer) isSecureRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return r.Context().Value(secureContextKeyInstance) != nil
}

func canonicalHost(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if i := strings.Index(v, ","); i != -1 {
		v = v[:i]
	}
	if strings.HasPrefix(v, "[") {
		if idx := strings.Index(v, "]"); idx != -1 {
			v = v[1:idx]
		}
	} else {
		if h, _, err := net.SplitHostPort(v); err == nil {
			v = h
		} else if i := strings.Index(v, ":"); i != -1 {
			v = v[:i]
		}
	}
	v = strings.Trim(v, "[]")
	return strings.TrimSuffix(strings.ToLower(v), ".")
}
