package domain

import (
	"maps"
	"slices"
	"time"
)

// App state records are persistence shapes: the store adapter serializes them as
// JSON, the apps use case orchestrates transitions. No secret VALUES
// ever appear in these records — only secret paths.

// AppStoreVersion is the single supported app-state format version.
const AppStoreVersion = 1

// AppDefaultRevisionRetention is the default count of unreferenced
// revisions kept per app. Revisions referenced by desired state,
// active services, or unfinished operations are always protected,
// even beyond this limit. Configurable in main installation config.
const AppDefaultRevisionRetention = 8

// App intent states for the durable apply protocol.
const (
	AppIntentStaged    = "staged"
	AppIntentCommitted = "committed"
	AppIntentApplied   = "applied"
)

// App operation step states.
const (
	AppStepPending   = "pending"
	AppStepSucceeded = "succeeded"
	AppStepFailed    = "failed"
	AppStepNotRun    = "not-run"
)

// AppServiceUnchanged is the result of a deploy step that kept the running
// container because its image, spec, and environment were already current.
// A succeeded step whose Detail starts with it reports this result.
const AppServiceUnchanged = "unchanged"

// AppServiceRemoved is the result of a step that retired a service and its
// container. A succeeded "service.<name>.remove" step reports this result.
const AppServiceRemoved = "removed"

// App operation outcomes over terminal per-service results.
const (
	AppOutcomeSuccess = "success"
	AppOutcomePartial = "partial"
	AppOutcomeFailed  = "failed"
)

// App owned-resource states.
const (
	AppResourceAttached = "attached"
	AppResourceRetained = "retained"
	// AppResourceReleased marks a volume whose owning app explicitly
	// released it. Only this state makes a volume prune-eligible, and
	// only when the runtime labels agree with the durable record.
	AppResourceReleased = "released"
)

// OwnerGordonBackend marks Gordon-generated loopback backend binds in
// the global reservation checkpoint (plan D3: loopback-only,
// generated, reserved, distinguishable from public routes).
const OwnerGordonBackend = "gordon-backend"

// AppListenerReservation is one global listener claim.
type AppListenerReservation struct {
	Proto   string `json:"proto"`
	IP      string `json:"ip,omitempty"`
	Port    int    `json:"port,omitempty"`
	Host    string `json:"host,omitempty"`
	Service string `json:"service"`
	App     string `json:"app"`
	Owner   string `json:"owner,omitempty"`
	Dual    *bool  `json:"dual,omitempty"`
	// ContainerID ties a Gordon-generated backend claim to the exact
	// container holding the bind, so old and replacement binds coexist
	// and release targets exactly one retired container.
	ContainerID string `json:"container_id,omitempty"`
}

// AppBackendBinds are the loopback binds the engine reports for the running
// container of one service, by container port.
type AppBackendBinds struct {
	App         string
	Service     string
	ContainerID string
	TCP         map[int]int
	UDP         map[int]int
}

// Claims returns the Gordon-generated reservations of the binds.
func (b AppBackendBinds) Claims() []AppListenerReservation {
	claims := make([]AppListenerReservation, 0, len(b.TCP)+len(b.UDP))
	add := func(proto string, binds map[int]int) {
		for _, port := range slices.Sorted(maps.Keys(binds)) {
			claims = append(claims, AppListenerReservation{
				Proto: proto, IP: "127.0.0.1", Port: binds[port], Service: b.Service, App: b.App,
				Owner: OwnerGordonBackend, ContainerID: b.ContainerID,
			})
		}
	}
	add("tcp", b.TCP)
	add("udp", b.UDP)
	return claims
}

// AppDesiredRevision is one accepted desired revision.
type AppDesiredRevision struct {
	SetImage        *AppSetImageProvenance   `json:"set_image,omitempty"`
	Revision        string                   `json:"revision"`
	App             string                   `json:"app"`
	Supersedes      string                   `json:"supersedes,omitempty"`
	AcceptedAt      time.Time                `json:"accepted_at"`
	SourceSHA256    string                   `json:"source_sha256"`
	Spec            AppSpec                  `json:"spec"`
	Reservations    []AppListenerReservation `json:"reservations"`
	SecretsRequired []string                 `json:"secrets_required"`
	SecretsEnv      map[string]string        `json:"secrets_env"`
	Status          string                   `json:"status"`
}

// AppBackend is one resolved service backend endpoint: the loopback
// address plus the Gordon-published host port for one container port,
// tied to the exact container holding the bind. The proxy and readiness
// dial this endpoint rootless-first; a zero Backend means unbound
// (fail closed, never fall back to container IPs).
type AppBackend struct {
	// Host is the loopback address (127.0.0.1) when bound, empty when not.
	Host string `json:"host,omitempty"`
	// Port is the Gordon-published host port.
	Port int `json:"port,omitempty"`
	// ContainerPort is the container port this endpoint serves.
	ContainerPort int `json:"container_port,omitempty"`
	// ContainerID is the exact container holding the bind.
	ContainerID string `json:"container_id,omitempty"`
}

// Resolved reports whether the backend endpoint is dialable.
func (b AppBackend) Resolved() bool {
	return b.Host != "" && b.Port > 0 && b.ContainerID != ""
}

// BackendFor resolves one container port to its loopback endpoint from
// the recorded binds. ContainerPort is always set (declared manifest
// port); Host/Port/ContainerID resolve only when the bind is recorded
// (zero Backend otherwise: fail closed).
func (s AppEffectiveService) BackendFor(containerPort int) AppBackend {
	return s.BackendForProtocol(containerPort, NetworkProtocolTCP)
}

// BackendForProtocol resolves a protocol-specific container port bind.
func (s AppEffectiveService) BackendForProtocol(containerPort int, protocol NetworkProtocol) AppBackend {
	backend := AppBackend{ContainerPort: containerPort}
	binds := s.BackendBinds
	if protocol == NetworkProtocolUDP {
		binds = s.UDPBackendBinds
	}
	hostPort, ok := binds[containerPort]
	if !ok || hostPort <= 0 || s.Container == "" {
		return backend
	}
	backend.Host = "127.0.0.1"
	backend.Port = hostPort
	backend.ContainerID = s.Container
	return backend
}

type AppEffectiveService struct {
	Resources *AppResources `json:"resources,omitempty"`
	// Policy is the installation policy the container was created with. Nil
	// for containers recorded before it was stored: unknown, not unlimited.
	Policy            *AppContainerPolicy `json:"policy,omitempty"`
	EffectiveRevision string              `json:"effective_revision"`
	ActivatedBy       string              `json:"activated_by"`
	ActivatedAt       time.Time           `json:"activated_at"`
	Image             string              `json:"image"`
	Digest            string              `json:"digest,omitempty"`
	Container         string              `json:"container,omitempty"`
	Spec              AppService          `json:"spec"`
	// BackendBinds maps container port -> 127.0.0.1 host port for the
	// Gordon-published loopback backends. Readiness and the proxy dial
	// these binds: they work rootless-first (no container-IP route
	// required) on Docker and Podman alike, and never expose backends
	// beyond loopback (04-network.md §4).
	BackendBinds    map[int]int `json:"backend_binds,omitempty"`
	UDPBackendBinds map[int]int `json:"udp_backend_binds,omitempty"`
}

// AppActive is the per-service effective state of one app.
type AppActive struct {
	App               string                         `json:"app"`
	ConvergedRevision string                         `json:"converged_revision"`
	Converged         bool                           `json:"converged"`
	Services          map[string]AppEffectiveService `json:"services"`
	Networks          []AppSharedNetwork             `json:"networks,omitempty"`
	StopIntent        bool                           `json:"stop_intent"`
}

// AppStopIntent is the durable running/stopped intent.
type AppStopIntent struct {
	App       string    `json:"app"`
	Stopped   bool      `json:"stopped"`
	UpdatedBy string    `json:"updated_by"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AppOperationStep is one durable journal step. Digest and Image are
// structured fields: a step that acquires or replaces an image records
// the pinned content digest and the runtime image reference here, so
// prune protection never has to parse human-readable Detail.
// AppOperationStep is one journaled step. Error carries a stable,
// log-free message; Diagnostics carries bounded application log output
// and is only returned to callers holding the logs read scope.
type AppOperationStep struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	Error  string `json:"error,omitempty"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
	// Digest pins the registry content digest this step resolved.
	Digest string `json:"digest,omitempty"`
	// Image is the runtime image reference this step acquired.
	Image string `json:"image,omitempty"`
	// Service names the app service this step applies to.
	Service string `json:"service,omitempty"`
	// Diagnostics is bounded, redacted failure output kept separate from
	// the stable Error. Retrieval requires the logs read scope.
	Diagnostics []string `json:"diagnostics,omitempty"`
}

// AppOperationRequest is the immutable identity of the mutation request
// one journal record answers: kind, app, requested revision, requested
// service. It is persisted with the claim so reusing one idempotency key
// for a different request is rejected instead of silently replaying
// another request's result. It never carries a secret value.
type AppOperationRequest struct {
	Image    string `json:"image,omitempty"`
	Kind     string `json:"kind"`
	App      string `json:"app"`
	Revision string `json:"revision,omitempty"`
	Service  string `json:"service,omitempty"`
}

// AppOperationKindDeploy is the operation kind of a revision deploy.
const AppOperationKindDeploy = "deploy"

// AppOperationRetention is the number of finished operation journals kept per
// app. A request key can be replayed only while its journal is kept.
const AppOperationRetention = 200

// AppOperationRequestFor builds the request identity of one app
// mutation from the caller's inputs: the resolved revision is never
// part of it, so a repeat of the same request always matches.
func AppOperationRequestFor(kind, app, revision, service string) AppOperationRequest {
	return AppOperationRequest{Kind: kind, App: app, Revision: revision, Service: service}
}

// AppOperation is one durable operation journal record.
type AppOperation struct {
	Principal     string             `json:"principal,omitempty"`
	Op            string             `json:"op"`
	Kind          string             `json:"kind"`
	App           string             `json:"app"`
	InputRevision string             `json:"input_revision"`
	StartedAt     time.Time          `json:"started_at"`
	Steps         []AppOperationStep `json:"steps"`
	Outcome       string             `json:"outcome,omitempty"`
	// Warnings are bounded, operator-actionable leftovers of this
	// operation: a container that could not be removed, or a backend
	// claim that could not be released. They never carry log content.
	Warnings []AppOperationWarning `json:"warnings,omitempty"`
	// Request is the immutable request identity this journal answers.
	// Records written by older binaries decode it as the zero value;
	// such a record is only reachable through its own key.
	Request AppOperationRequest `json:"request,omitempty"`
}

// AppOperationWarning records one bounded leftover of an operation.
type AppOperationWarning struct {
	Service  string `json:"service,omitempty"`
	Leftover string `json:"leftover,omitempty"`
	Detail   string `json:"detail"`
}

// Terminal reports whether the operation reached a terminal outcome. A
// non-terminal operation is either in flight or was interrupted; its
// effects must never be re-executed under the same key.
func (o AppOperation) Terminal() bool {
	return o.Outcome != ""
}

// AppApplyIntent is one durable apply intent.
type AppApplyIntent struct {
	Intent       string                   `json:"intent"`
	App          string                   `json:"app"`
	State        string                   `json:"state"`
	Revision     string                   `json:"revision"`
	Supersedes   string                   `json:"supersedes,omitempty"`
	SourceSHA256 string                   `json:"source_sha256"`
	Spec         AppSpec                  `json:"spec"`
	Reservations []AppListenerReservation `json:"reservations"`
	CreatedAt    time.Time                `json:"created_at"`
}

// AppOwnedVolume tracks one app-owned volume.
type AppOwnedVolume struct {
	Name        string `json:"name"`
	Service     string `json:"service"`
	RuntimeName string `json:"runtime_name"`
	State       string `json:"state"`
}

// AppOwnedSecret tracks one app-referenced secret (path only, never value).
type AppOwnedSecret struct {
	Service string `json:"service"`
	Env     string `json:"env"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	State   string `json:"state"`
}

// AppOwnedNetwork tracks one app network.
type AppOwnedNetwork struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

// AppServiceRecovery tracks per-service restart-safety flags.
type AppServiceRecovery struct {
	RestartUnsafe bool `json:"restart_unsafe"`
}

// AppRecoveryInhibition is a durable, generation-scoped recovery
// inhibition record. It names one exact container ID that must never be
// started or restarted by boot or periodic recovery, because a
// replacement may already have written to a volume that this generation
// still owns. It carries no secret values. RestartUnsafe is a different
// fact (a successful volume deployment also sets it) and never implies
// inhibition.
type AppRecoveryInhibition struct {
	App         string    `json:"app"`
	AppID       string    `json:"app_id,omitempty"`
	Service     string    `json:"service"`
	ContainerID string    `json:"container_id"`
	Reason      string    `json:"reason"`
	Operation   string    `json:"operation,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	// StopGrace is the effective stop grace of the generation to retire
	// (retirement-pending only). Zero, as in records written before it
	// existed, means the app default.
	StopGrace time.Duration `json:"stop_grace,omitempty"`
}

// AppRecoveryInhibition reasons.
const (
	// AppInhibitReplacementPending marks the generation being replaced
	// while a volume-owning candidate may already be writing.
	AppInhibitReplacementPending = "replacement-pending"
	// AppInhibitRetirementPending marks a superseded generation that an
	// overlap replacement left running beside its published successor. The
	// periodic reconciliation retires it, with StopGrace, once the
	// successor is verified and routed; it is never retired, and the
	// marker is dropped, while ACTIVE names it.
	AppInhibitRetirementPending = "retirement-pending"
)

// AppOwnership is the ownership record for one app.
// ID is the stable internal UUID, distinct from the public name.
// Remove frees the name but retains volumes/secrets under the old ID
// with their exact ownership records; a new app reusing the name
// never implicitly adopts them.
// AppOwnedImage tracks one app-pinned image (reference and digest only,
// never credentials).
//
//nolint:revive // Stutter matches the sibling AppOwned* record names.
type AppOwnedImage struct {
	Service   string `json:"service"`
	Reference string `json:"reference"`
	Digest    string `json:"digest,omitempty"`
	State     string `json:"state"`
}

type AppOwnership struct {
	App      string                        `json:"app"`
	ID       string                        `json:"id,omitempty"`
	Volumes  []AppOwnedVolume              `json:"volumes"`
	Services map[string]AppServiceRecovery `json:"services"`
	Secrets  []AppOwnedSecret              `json:"secrets"`
	Networks []AppOwnedNetwork             `json:"networks"`
	Images   []AppOwnedImage               `json:"images"`
}

// AppStoreCheckpoint is the global reservation checkpoint.
type AppStoreCheckpoint struct {
	Version      int                      `json:"version"`
	Reservations []AppListenerReservation `json:"reservations"`
}
