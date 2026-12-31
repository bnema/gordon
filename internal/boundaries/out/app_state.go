package out

import (
	"context"
	"time"

	"github.com/bnema/gordon/internal/domain"
)

// AppState persists desired/active app state, reservations, intents,
// operation journals, and ownership records. Implemented by the bbolt
// appstate adapter; consumed whole by the deployment engine. Other use
// cases depend on the narrower AppStateReader, AppCatalogReader, or
// AppApplyStore ports.
// All methods are safe for concurrent use within one process;
// cross-process coordination is owned by the implementation
// (store.lock flock). No secret values pass through this boundary.
type AppState interface {
	// Close releases the durable store and its process lock.
	Close() error

	// Recover completes committed-but-unmaterialized apply intents
	// before any new mutation is accepted (recovery-before-mutation). An app
	// with a corrupt record is logged and left untouched; the others are
	// recovered. New operations on that app then fail with
	// ErrAppStateCorrupt.
	Recover(ctx context.Context) error

	// LoadRecoveryInhibitions returns every durable recovery-inhibition
	// record of one app. Boot and periodic recovery must refuse to
	// start or restart an inhibited container ID.
	LoadRecoveryInhibitions(ctx context.Context, app string) ([]domain.AppRecoveryInhibition, error)

	// SaveRecoveryInhibition durably records one generation-scoped
	// recovery inhibition. Repeated calls for the same
	// (app, service, container ID) replace the existing record.
	SaveRecoveryInhibition(ctx context.Context, inhibition domain.AppRecoveryInhibition) error

	// ClearRecoveryInhibition drops the inhibition of one exact
	// generation. Clearing an absent record is not an error.
	ClearRecoveryInhibition(ctx context.Context, app, service, containerID string) error

	// LoadCheckpoint returns the global reservation checkpoint.
	LoadCheckpoint(ctx context.Context) (domain.AppStoreCheckpoint, error)

	// AppExists reports whether the app has a live identity: desired
	// state, active state, or an ownership incarnation. It never creates
	// state. A retired app whose only remaining record is an operation
	// journal does not exist (its own key still replays through
	// ClaimOperation).
	AppExists(ctx context.Context, app string) (bool, error)

	// RegisterBackendBinds records Gordon-generated loopback backend
	// binds (owner gordon-backend) in the global checkpoint. It fails
	// closed on conflict with another app's desired/active/in-flight
	// claim. Old binds stay claimed until ReleaseBackendBinds after
	// verified withdrawal; same-app claims never self-conflict.
	RegisterBackendBinds(ctx context.Context, binds []domain.AppListenerReservation) error

	// ReplaceBackendBinds makes live the only trusted backend binds: in one
	// transaction it replaces every Gordon-generated claim and every bind
	// recorded in ACTIVE. A service absent from live keeps no bind. Ports
	// claimed twice in live are dropped for both services. Only boot recovery
	// calls it, before anything is published. An app with a corrupt record
	// keeps its public reservations as they are; its binds are still replaced
	// when ACTIVE can be read.
	ReplaceBackendBinds(ctx context.Context, live []domain.AppBackendBinds) error

	// ReleaseBackendBinds drops the Gordon-generated loopback claims of one
	// container that no longer holds them, and the binds ACTIVE records for
	// that container. Unknown claims are ignored.
	ReleaseBackendBinds(ctx context.Context, app, containerID string) error

	// ReleaseBackendClaim drops one Gordon-generated loopback claim and, in
	// the same transaction, the bind ACTIVE records for its container,
	// protocol and host port. A claim no longer recorded changes nothing.
	// Other claims and binds of the container stay.
	ReleaseBackendClaim(ctx context.Context, claim domain.AppListenerReservation) error

	// ClearServiceBinds drops the backend binds ACTIVE records for one
	// service and changes nothing else: reservations and claims stay. It
	// reads no other record, so traffic of an app with an unreadable one can
	// still be withdrawn. A service without binds is not an error.
	ClearServiceBinds(ctx context.Context, app, service string) error

	// SetServiceBinds records the backend binds of one service in ACTIVE, only
	// while ACTIVE names that container and effective revision; otherwise it
	// fails with ErrAppStateConflict. Like ClearServiceBinds it changes nothing
	// else, so an app with an unreadable record can stay routed. Claims are
	// registered separately, before.
	SetServiceBinds(ctx context.Context, app, service, containerID, revision string, tcp, udp map[int]int) error

	// CheckReadable fails with ErrAppStateCorrupt when a record that new
	// work on the app depends on cannot be decoded. An unknown app passes.
	CheckReadable(ctx context.Context, app string) error

	// ListApps returns normalized names of apps with any state.
	ListApps(ctx context.Context) ([]string, error)

	// LoadDesired returns the latest accepted desired revision.
	// ok is false when the app has no desired state.
	LoadDesired(ctx context.Context, app string) (domain.AppDesiredRevision, bool, error)

	// LoadRevision returns one immutable revision by id.
	LoadRevision(ctx context.Context, app, revision string) (domain.AppDesiredRevision, error)

	// LoadActive returns the per-service effective state.
	// ok is false when the app was never deployed.
	LoadActive(ctx context.Context, app string) (domain.AppActive, bool, error)

	// LoadIntent returns the durable stopped/running intent.
	LoadIntent(ctx context.Context, app string) (domain.AppStopIntent, error)

	// SaveIntent persists running/stopped intent.
	SaveIntent(ctx context.Context, intent domain.AppStopIntent) error

	// LoadOwnership returns the ownership record (zero value when absent).
	LoadOwnership(ctx context.Context, app string) (domain.AppOwnership, error)

	// SaveOwnership persists the ownership record.
	SaveOwnership(ctx context.Context, ownership domain.AppOwnership) error

	// AcceptApply durably accepts one apply intent: it stages the full
	// candidate, commits it (the single atomic commit point), and
	// materializes the revision, desired pointer, and reservation
	// checkpoint. Each step is its own transaction, so a crash after the
	// commit is finished by Recover and a staged orphan is swept by GC.
	// A garbage-collection failure after materialization is logged and
	// does not fail the accepted apply.
	AcceptApply(ctx context.Context, intent domain.AppApplyIntent) error

	// AcceptSetImage atomically checks the request key, desired revision and
	// app incarnation, then writes revision, desired and a protective journal.
	AcceptSetImage(ctx context.Context, rev domain.AppDesiredRevision, op domain.AppOperation) (existing *domain.AppOperation, claimed bool, err error)

	// SaveOperation persists an operation journal record atomically.
	SaveOperation(ctx context.Context, op domain.AppOperation) error

	// ClaimOperation is the single atomic check-and-write point for one
	// mutation request key. Absent key: the candidate is persisted as an
	// in-flight journal and claimed is true. Same key with the same
	// request identity: the stored journal is returned and claimed is
	// false, meaning the caller must not execute the request's effects
	// again. Same key with a different request identity:
	// ErrAppStateConflict. Absent key for an app with no desired, active,
	// or ownership incarnation: ErrAppNotFound, writing nothing. A
	// concurrent claim of the same key never creates a second journal.
	ClaimOperation(ctx context.Context, candidate domain.AppOperation) (existing domain.AppOperation, claimed bool, err error)

	// LoadOperation returns one operation journal record.
	LoadOperation(ctx context.Context, app, opID string) (domain.AppOperation, error)

	// LoadLatestOperation returns the most recently started operation.
	LoadLatestOperation(ctx context.Context, app string) (domain.AppOperation, bool, error)

	// SaveActive persists the per-service effective state.
	SaveActive(ctx context.Context, active domain.AppActive) error

	// RetireApp atomically ends an app's incarnation: it archives the
	// live ownership record with every resource marked retained, drops
	// the live ownership record, resets the app UUID so a reapply
	// allocates a new incarnation, and clears desired, active, intent,
	// staged intents, and revisions. Retained resources stay protected
	// by the archived record and can never be adopted by a name reuse.
	RetireApp(ctx context.Context, app string) error
}

// AppStateReader is the ACTIVE/intent subset read paths need.
// Narrower than AppState so read paths never gain write access.
type AppStateReader interface {
	ListApps(ctx context.Context) ([]string, error)
	LoadActive(ctx context.Context, app string) (domain.AppActive, bool, error)
	LoadIntent(ctx context.Context, app string) (domain.AppStopIntent, error)
}

// AppCatalogReader is the read-only view the app administration read
// model needs: identity, desired/active state, and operation journals.
type AppCatalogReader interface {
	AppStateReader
	AppExists(ctx context.Context, app string) (bool, error)
	LoadDesired(ctx context.Context, app string) (domain.AppDesiredRevision, bool, error)
	LoadRevision(ctx context.Context, app, revision string) (domain.AppDesiredRevision, error)
	LoadOwnership(ctx context.Context, app string) (domain.AppOwnership, error)
	LoadOperation(ctx context.Context, app, opID string) (domain.AppOperation, error)
	LoadLatestOperation(ctx context.Context, app string) (domain.AppOperation, bool, error)
}

// AppApplyStore is what accepting desired configuration needs: recovery
// before mutation, conflict inputs, and one durable accept.
type AppApplyStore interface {
	Recover(ctx context.Context) error
	// CheckReadable fails with ErrAppStateCorrupt when a record that new
	// work on the app depends on cannot be decoded.
	CheckReadable(ctx context.Context, app string) error
	LoadCheckpoint(ctx context.Context) (domain.AppStoreCheckpoint, error)
	LoadDesired(ctx context.Context, app string) (domain.AppDesiredRevision, bool, error)
	LoadActive(ctx context.Context, app string) (domain.AppActive, bool, error)
	// LoadRevision reads the app env of the revisions ACTIVE services were
	// activated from, so diffs compare against what actually runs.
	LoadRevision(ctx context.Context, app, revision string) (domain.AppDesiredRevision, error)
	AcceptApply(ctx context.Context, intent domain.AppApplyIntent) error
}

// AppTrafficRefresher is the app-facing traffic contract: one serialized
// HTTP/L4 publish boundary with three operations: holding one service
// during a handover, fail-closed withdrawal of one service, and full
// publication of current verified state. Every operation reads the latest
// validated config at call time and is serialized against reload and other
// rebuilds so a stale config can never win. WithdrawService must leave no
// forwarding for the named service once it returns nil; failing loudly is
// preferred to leaving stale L4 forwarding behind.
type AppTrafficRefresher interface {
	// HoldService clears recorded binds and holds HTTP/TCP traffic until
	// publication of a ready backend or the process-local deadline. A
	// failed HoldService may leave the hold registered: the caller then
	// releases it with WithdrawService.
	HoldService(ctx context.Context, app, service string, until time.Time) error
	// RebuildTraffic re-projects verified ACTIVE state and applies the
	// full HTTP/L4 graph.
	RebuildTraffic(ctx context.Context) error
	// WithdrawService publishes the current graph without the named
	// app service, so a dead or unverified backend stops receiving
	// traffic. A nil return means stale forwarding is proven disabled.
	// It drops any hold of the service.
	WithdrawService(ctx context.Context, app, service string) error
	// WithdrawServiceState drops the named service's hold and recorded
	// backend binds in ACTIVE without applying the graph. It is the canonical
	// state-only withdrawal: ready-path failures use it when the
	// caller already owns publication (or none is due), so no second
	// routing-state write races the serialized WithdrawService path.
	WithdrawServiceState(ctx context.Context, app, service string) error
}
