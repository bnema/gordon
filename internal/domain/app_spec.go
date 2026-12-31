package domain

import (
	"fmt"
	"maps"
	"net"
	"net/netip"
	"path"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// App manifest validation is owned by the domain.
// The parser adapter (internal/adapters/in/appmanifest) decodes TOML
// into these types; all semantic rules live here, not in the parser.

var (
	appNamePattern     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	serviceNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9_.\-]{0,61}[a-z0-9])?$`)
	dnsLabelPattern    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	dnsOptionPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]+(:[0-9]{1,3})?$`)
)

// Reserved app names that collide with installation identity.
var reservedAppNames = map[string]struct{}{
	"gordon":    {},
	"registry":  {},
	"admin":     {},
	"localhost": {},
}

// App readiness types. HTTP is new in v3.
const (
	AppReadinessNone = "none"
	AppReadinessTCP  = "tcp"
	AppReadinessHTTP = "http"
	AppReadinessLog  = "log"
)

// App TLS modes for HTTP interfaces.
const (
	AppTLSAuto   = "auto"
	AppTLSAlways = "always"
	AppTLSNever  = "never"
)

// App visibility modes for HTTP interfaces. public keeps the historical
// host/TLS plane; internal is reachable only from the app private network.
const (
	AppVisibilityPublic   = "public"
	AppVisibilityInternal = "internal"
)

// App database engines. Only postgres in v3.
const (
	AppDBPostgres = "postgres"
)

// Backup schedules reuse the BackupSchedule vocabulary.
var appBackupSchedules = map[string]struct{}{
	"hourly":  {},
	"daily":   {},
	"weekly":  {},
	"monthly": {},
}

// App size/time bounds frozen by the contract.
const (
	// MaxAppEnvValueLen caps a single [env] value.
	MaxAppEnvValueLen = 64 * 1024
	// AppDefaultReadinessTimeout applies when timeout is unset.
	AppDefaultReadinessTimeout = 30 * time.Second
	// AppMinReadinessTimeout bounds readiness timeout below.
	AppMinReadinessTimeout = time.Second
	// AppMaxReadinessTimeout bounds readiness timeout above.
	AppMaxReadinessTimeout = 10 * time.Minute
	// AppDefaultStopGrace applies when stop_grace is unset.
	AppDefaultStopGrace = 30 * time.Second
	// AppMaxStopGrace caps stop_grace.
	AppMaxStopGrace = 5 * time.Minute
)

// AppSpec is the normalized form of one app manifest file.
type AppSpec struct {
	Name     string
	Env      map[string]string
	Services []AppService
	Networks []AppSharedNetwork
}

// AppService is one explicitly named image-backed service.
// v3 runs exactly one container per service: no replicas field.
// RCON is ordinary TCP: use TCP interfaces, no special RCON kind.
type AppService struct {
	Resources AppResources
	Name      string
	Image     string
	Command   []string
	StopGrace time.Duration
	// DNS lists upstream resolver IPs for the container. On a network with
	// a runtime resolver they become its upstreams; they do not replace it.
	// Empty keeps the runtime default.
	DNS []string `json:",omitempty"`
	// DNSOptions lists resolv.conf options (for example "ndots:1").
	DNSOptions []string `json:",omitempty"`
	Readiness  AppReadiness
	HTTP       []AppHTTPInterface
	TCP        []AppTCPInterface
	UDP        []AppUDPInterface
	// Env is non-secret per-service environment. It overrides app-wide
	// [env] for the same key; its keys must be disjoint from Secrets.
	Env     map[string]string
	Secrets map[string]string
	// SecretFiles lists the Secrets env keys delivered as read-only files
	// under /run/secrets instead of env values. Sorted, nil when empty;
	// keys absent from it are delivered as env.
	SecretFiles []string
	Volumes     []AppVolume
	Binds       []AppBind
	// Devices lists logical device names granted by administrative
	// [app_devices] policy. Names resolve to CDI device IDs at activation
	// time; the logical names (not host resolution) persist in revisions.
	Devices []string
	// Capabilities lists logical capability-policy names granted by
	// administrative [app_capabilities] policy. Names resolve to Linux
	// capabilities added on top of Gordon's defaults at activation time;
	// the logical names (not the resolution) persist in revisions.
	Capabilities []string
	Databases    []AppDatabase
	Backup       AppBackup
	// LogExportDisabled opts the service out of OTLP log export. The
	// manifest resolves it from [services.<name>.telemetry] logs, then
	// the app-level [telemetry] logs, then the default (export on). The
	// zero value keeps export enabled for states persisted before the
	// field existed.
	LogExportDisabled bool
}

// AppReadiness is the explicit readiness check for a service.
type AppReadiness struct {
	Type     string
	Path     string
	Contains string
	Port     int
	Timeout  time.Duration
}

// AppHTTPInterface is one HTTP service interface. Visibility is explicit
// interface state: public HTTP keeps the historical host/TLS behavior,
// internal HTTP declares neither host nor tls and is reachable only from
// the app private network.
type AppHTTPInterface struct {
	Host string
	Port int
	TLS  string
	// Visibility is public or internal. The zero value normalizes to
	// public when read or projected, so manifests and stored state
	// written before visibility existed keep their meaning.
	Visibility string
}

// EffectiveVisibility normalizes absent visibility to public.
func (h AppHTTPInterface) EffectiveVisibility() string {
	if h.Visibility == "" {
		return AppVisibilityPublic
	}
	return h.Visibility
}

// IsPublic reports whether the interface is served on the public plane.
func (h AppHTTPInterface) IsPublic() bool {
	return h.EffectiveVisibility() == AppVisibilityPublic
}

// IsInternal reports whether the interface is reachable only from the
// app private network.
func (h AppHTTPInterface) IsInternal() bool {
	return h.EffectiveVisibility() == AppVisibilityInternal
}

// IsPublicHTTP reports whether a service declares at least one
// effective-public HTTP interface.
func (s AppService) IsPublicHTTP() bool {
	for _, h := range s.HTTP {
		if h.IsPublic() {
			return true
		}
	}
	return false
}

// InternallyOnlyPort reports whether port is declared by internal HTTP
// interfaces and by no externally backed HTTP/TCP interface. Such a port
// is reached over the private network only and must never gain a host
// publication, including through readiness metadata.
func (s AppService) InternallyOnlyPort(port int) bool {
	internal := false
	for _, h := range s.HTTP {
		if h.Port != port {
			continue
		}
		if !h.IsInternal() {
			return false
		}
		internal = true
	}
	for _, t := range s.TCP {
		if t.Port == port {
			return false
		}
	}
	return internal
}

// AppTCPInterface is one TCP service interface.
type AppTCPInterface struct {
	Entrypoint string
	Port       int
	Publish    string
}

// AppUDPInterface is one UDP service interface.
type AppUDPInterface struct {
	Entrypoint string
	Port       int
	Publish    string
}

// AppVolume is one named volume mount.
type AppVolume struct {
	Name     string
	Path     string
	ReadOnly bool
}

// AppBind is one named read-only host bind mount.
// Name is the stable identity reused across deploys; Path is the
// container destination.
type AppBind struct {
	Name     string
	Path     string
	ReadOnly bool
}

// AppDatabase is one explicit database declaration.
type AppDatabase struct {
	Name     string
	Type     string
	Schedule string
}

// AppBackup declares backup targets by reference.
type AppBackup struct {
	Postgres []string
	Volume   []string
}

// AppSharedNetwork is one shared-network membership declaration.
type AppSharedNetwork struct {
	Network  string
	Services []string
	Aliases  []string
}

// ValidateAppName checks the app identity rules.
func ValidateAppName(name string) error {
	if !appNamePattern.MatchString(name) {
		return fmt.Errorf("%w: app name %q must be a DNS label (lowercase alphanumerics and hyphens, max 63)", ErrInvalidAppSpec, name)
	}
	if strings.Contains(name, "--") {
		return fmt.Errorf("%w: app name %q must not contain -- (reserved separator)", ErrInvalidAppSpec, name)
	}
	if _, reserved := reservedAppNames[strings.ToLower(name)]; reserved {
		return fmt.Errorf("%w: app name %q is reserved", ErrInvalidAppSpec, name)
	}
	return nil
}

// ValidateServiceName checks the service identity rules.
func ValidateServiceName(name string) error {
	if !serviceNamePattern.MatchString(name) {
		return fmt.Errorf("%w: service name %q must match [a-z0-9_.-], max 63", ErrInvalidAppSpec, name)
	}
	return nil
}

// ValidateVolumeName checks volume names (service charset plus -- ban).
func ValidateVolumeName(name string) error {
	if err := ValidateServiceName(name); err != nil {
		return err
	}
	if strings.Contains(name, "--") {
		return fmt.Errorf("%w: volume name %q must not contain -- (reserved separator)", ErrInvalidAppSpec, name)
	}
	return nil
}

// ValidateSecretName checks service-local secret names.
func ValidateSecretName(name string) error {
	return ValidateServiceName(name)
}

// ValidateBindName checks the stable bind identity (service charset plus -- ban).
func ValidateBindName(name string) error {
	if !serviceNamePattern.MatchString(name) {
		return fmt.Errorf("%w: bind name %q must match [a-z0-9_.-], max 63", ErrInvalidAppSpec, name)
	}
	if strings.Contains(name, "--") {
		return fmt.Errorf("%w: bind name %q must not contain -- (reserved separator)", ErrInvalidAppSpec, name)
	}
	return nil
}

// sensitiveBindDestinations lists container paths a manifest bind must never
// shadow. Server policy may refuse more, but these are always sensitive.
var sensitiveBindDestinations = map[string]struct{}{
	"/":     {},
	"/proc": {},
	"/sys":  {},
	"/dev":  {},
	"/boot": {},
}

// IsSensitiveBindDestination reports whether dest is a reserved container path
// or lies below one. Mounting a child such as /proc/self is as dangerous as
// shadowing the reserved root itself.
func IsSensitiveBindDestination(dest string) bool {
	if dest == "/" {
		return true
	}
	for reserved := range sensitiveBindDestinations {
		if reserved != "/" && (dest == reserved || strings.HasPrefix(dest, reserved+"/")) {
			return true
		}
	}
	return false
}

// ValidateMountDestination refuses characters a container engine reads as
// mount syntax. Engines parse "name:path:options" and comma-separated option
// lists, so a ':' or ',' in a destination would let a manifest choose mount
// options; with Podman that includes an overlay upper directory on the host.
func ValidateMountDestination(dest string) error {
	if strings.ContainsFunc(dest, func(r rune) bool { return r == ':' || r == ',' || unicode.IsControl(r) }) {
		return fmt.Errorf("%w: mount destination must not contain ':', ',' or control characters", ErrInvalidAppSpec)
	}
	return nil
}

// ValidateBindDestination checks one bind destination: absolute, clean,
// normalized, and never a sensitive container path. It is pure and reusable
// by manifest validation and by server-side source policy.
func ValidateBindDestination(dest string) error {
	if dest == "" {
		return fmt.Errorf("%w: bind destination must not be empty", ErrInvalidAppSpec)
	}
	if !path.IsAbs(dest) {
		return fmt.Errorf("%w: bind destination %q must be absolute", ErrInvalidAppSpec, dest)
	}
	if path.Clean(dest) != dest {
		return fmt.Errorf("%w: bind destination %q must be a normalized clean path", ErrInvalidAppSpec, dest)
	}
	if err := ValidateMountDestination(dest); err != nil {
		return err
	}
	if IsSensitiveBindDestination(dest) {
		return fmt.Errorf("%w: bind destination %q is a sensitive container path", ErrInvalidAppSpec, dest)
	}
	return nil
}

// NormalizeServiceName applies the runtime-identifier normalization.
func NormalizeServiceName(name string) string {
	return strings.NewReplacer(".", "-", "_", "-", "/", "-").Replace(name)
}

// LogicalServiceIdentity returns the stable gordon-<app>--<service> identity.
func LogicalServiceIdentity(app, service string) string {
	return "gordon-" + app + "--" + NormalizeServiceName(service)
}

// RuntimeVolumeName returns the generated gordon-<app>--<service>--vol--<name>.
func RuntimeVolumeName(app, service, volume string) string {
	return LogicalServiceIdentity(app, service) + "--vol--" + volume
}

// AppSecretPath returns the pass path gordon/apps/<app>/<service>/<name>.
// Prefer AppSecretPathForID when the stable internal UUID is known:
// the UUID-keyed path survives name reuse without implicit adoption.
func AppSecretPath(app, service, name string) string {
	return AppSecretPathForID(app, app, service, name)
}

// AppSecretPathForID returns the pass path for one secret. id is the
// stable internal UUID; app is the public name used as a fallback when
// id is empty (legacy records written before UUID assignment). New
// writes must always pass the record ID so a removed app's secrets are
// never implicitly adopted by a new app reusing the name.
func AppSecretPathForID(id, app, service, name string) string {
	key := id
	if key == "" {
		key = app
	}
	return "gordon/apps/" + key + "/" + NormalizeServiceName(service) + "/" + name
}

// CanonicalHTTPHost lowercases and strips a trailing dot.
func CanonicalHTTPHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	return strings.TrimSuffix(host, ".")
}

// ParsePublish splits a publish bind into host and port.
// Acceptable forms: "IP:port" or "port". Hostnames are rejected.
func ParsePublish(publish string) (string, int, error) {
	publish = strings.TrimSpace(publish)
	if publish == "" {
		return "", 0, fmt.Errorf("%w: publish must not be empty", ErrInvalidAppSpec)
	}
	host := ""
	portText := publish
	if h, p, err := net.SplitHostPort(publish); err == nil {
		host = h
		portText = p
	}
	if host != "" && net.ParseIP(host) == nil {
		return "", 0, fmt.Errorf("%w: publish host %q must be a literal IP, not a hostname", ErrInvalidAppSpec, host)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("%w: publish port %q must be 1-65535", ErrInvalidAppSpec, portText)
	}
	return host, port, nil
}

// Validate checks the full normalized spec.
func (s AppSpec) Validate() error {
	return s.validateFull()
}

// CheckEnvSecretCollisions re-validates [env] and [services.<name>.env]
// key disjointness from secrets on a
// stored spec. Deployment preflight calls it defensively before any
// workload mutation; overlapping keys are invalid with no precedence.
func (s AppSpec) CheckEnvSecretCollisions() error {
	return checkEnvSecretKeyDisjoint(s)
}

// validateFull runs the full normalized validation.
func (s AppSpec) validateFull() error {
	if err := ValidateAppName(s.Name); err != nil {
		return err
	}
	if len(s.Services) == 0 {
		return fmt.Errorf("%w: app %q must declare at least one service", ErrInvalidAppSpec, s.Name)
	}
	if err := s.validateEnv(); err != nil {
		return err
	}
	if err := s.validateServices(); err != nil {
		return err
	}
	if err := checkEnvSecretKeyDisjoint(s); err != nil {
		return err
	}
	if err := checkVolumeOwnership(s); err != nil {
		return err
	}
	return s.validateNetworks()
}

// validateNetworks checks every shared-network declaration. An app declares
// one block per network: memberships and diffs are keyed by network name.
func (s AppSpec) validateNetworks() error {
	seen := map[string]struct{}{}
	for i := range s.Networks {
		if err := s.Networks[i].validate(s); err != nil {
			return err
		}
		name := s.Networks[i].Network
		if _, ok := seen[name]; ok {
			return fmt.Errorf("%w: shared network %q is declared more than once", ErrInvalidAppSpec, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// validateEnv checks app-wide public environment values.
func (s AppSpec) validateEnv() error {
	return validatePublicEnv("", s.Env)
}

// validatePublicEnv checks non-secret environment values. scope prefixes
// error messages ("" for app-wide env, a service label otherwise). Shared
// by app-wide [env] and [services.<name>.env].
func validatePublicEnv(scope string, env map[string]string) error {
	for key, value := range env {
		if err := ValidateEnvKey(key); err != nil {
			return fmt.Errorf("%w: %senv key %q: %v", ErrInvalidAppSpec, scope, key, err)
		}
		if strings.Contains(value, "\n") {
			return fmt.Errorf("%w: %senv value for %q must not contain newlines", ErrInvalidAppSpec, scope, key)
		}
		if len(value) == 0 || len(value) > MaxAppEnvValueLen {
			return fmt.Errorf("%w: %senv value for %q must be 1-%d bytes", ErrInvalidAppSpec, scope, key, MaxAppEnvValueLen)
		}
		if ContainsSecretReference(value) {
			return fmt.Errorf("%w: %senv value for %q must not contain secret references", ErrInvalidAppSpec, scope, key)
		}
	}
	return nil
}

// validateServices checks service identity uniqueness and delegates per-service rules.
func (s AppSpec) validateServices() error {
	seenServices := map[string]struct{}{}
	seenNormalized := map[string]string{}
	for i := range s.Services {
		svc := &s.Services[i]
		if err := ValidateServiceName(svc.Name); err != nil {
			return err
		}
		if _, ok := seenServices[svc.Name]; ok {
			return fmt.Errorf("%w: duplicate service name %q", ErrInvalidAppSpec, svc.Name)
		}
		seenServices[svc.Name] = struct{}{}
		normalized := NormalizeServiceName(svc.Name)
		if prev, ok := seenNormalized[normalized]; ok {
			return fmt.Errorf("%w: service name %q normalizes to the same runtime identifier as %q", ErrInvalidAppSpec, svc.Name, prev)
		}
		seenNormalized[normalized] = svc.Name
		if err := svc.validate(); err != nil {
			return err
		}
	}
	return nil
}

// checkEnvSecretKeyDisjoint enforces [env] and [services.<name>.env] keys
// disjoint from the secret map keys of the services they reach.
func checkEnvSecretKeyDisjoint(s AppSpec) error {
	for _, svc := range s.Services {
		for key := range svc.Secrets {
			if _, ok := s.Env[key]; ok {
				return fmt.Errorf("%w: env key %q collides with a secret key in service %q", ErrInvalidAppSpec, key, svc.Name)
			}
			if _, ok := svc.Env[key]; ok {
				return fmt.Errorf("%w: service %q env key %q collides with a secret key", ErrInvalidAppSpec, svc.Name, key)
			}
		}
		for _, key := range svc.SecretFiles {
			fileKey := SecretFileEnvKey(key)
			if _, ok := s.Env[fileKey]; ok {
				return fmt.Errorf("%w: env key %q collides with a secret file key in service %q", ErrInvalidAppSpec, fileKey, svc.Name)
			}
			if _, ok := svc.Env[fileKey]; ok {
				return fmt.Errorf("%w: service %q env key %q collides with a secret file key", ErrInvalidAppSpec, svc.Name, fileKey)
			}
		}
	}
	return nil
}

// checkVolumeOwnership enforces one claimant per volume name.
func checkVolumeOwnership(s AppSpec) error {
	claimants := map[string]string{}
	for _, svc := range s.Services {
		for _, vol := range svc.Volumes {
			if prev, ok := claimants[vol.Name]; ok {
				return fmt.Errorf("%w: volume %q claimed by both %q and %q", ErrInvalidAppSpec, vol.Name, prev, svc.Name)
			}
			claimants[vol.Name] = svc.Name
		}
	}
	return nil
}

// validate checks one service.
func (s *AppService) validate() error {
	if err := s.Resources.Validate(s.Name); err != nil {
		return err
	}
	if strings.TrimSpace(s.Image) == "" {
		return fmt.Errorf("%w: service %q requires an image", ErrInvalidAppSpec, s.Name)
	}
	if s.StopGrace <= 0 || s.StopGrace > AppMaxStopGrace {
		return fmt.Errorf("%w: service %q stop_grace must be within (0, 5m]", ErrInvalidAppSpec, s.Name)
	}
	if err := s.validateDNS(); err != nil {
		return err
	}
	if err := s.Readiness.validate(s); err != nil {
		return err
	}
	if err := s.validateInterfaces(); err != nil {
		return err
	}
	if err := validatePublicEnv(fmt.Sprintf("service %q ", s.Name), s.Env); err != nil {
		return err
	}
	if err := s.validateSecrets(); err != nil {
		return err
	}
	volumes, err := s.validateVolumes()
	if err != nil {
		return err
	}
	if err := s.validateBinds(); err != nil {
		return err
	}
	if err := s.validateDevices(); err != nil {
		return err
	}
	if err := s.validateCapabilities(); err != nil {
		return err
	}
	if err := s.validateDatabases(volumes); err != nil {
		return err
	}
	return nil
}

// AppMaxDNSServers caps dns entries: Docker's embedded resolver and glibc
// use at most three servers.
const AppMaxDNSServers = 3

// validateDNS checks resolver addresses and options.
func (s *AppService) validateDNS() error {
	if _, err := s.DNSAddrs(); err != nil {
		return err
	}
	for _, opt := range s.DNSOptions {
		if !dnsOptionPattern.MatchString(opt) {
			return fmt.Errorf("%w: service %q dns_options entry %q is invalid", ErrInvalidAppSpec, s.Name, opt)
		}
	}
	return nil
}

// DNSAddrs parses and checks the resolver addresses, nil when DNS is unset.
func (s AppService) DNSAddrs() ([]netip.Addr, error) {
	if len(s.DNS) == 0 {
		return nil, nil
	}
	if len(s.DNS) > AppMaxDNSServers {
		return nil, fmt.Errorf("%w: service %q dns allows at most %d servers", ErrInvalidAppSpec, s.Name, AppMaxDNSServers)
	}
	addrs := make([]netip.Addr, 0, len(s.DNS))
	for _, raw := range s.DNS {
		addr, err := netip.ParseAddr(raw)
		if err != nil || addr.Zone() != "" {
			return nil, fmt.Errorf("%w: service %q dns %q is not an IP address", ErrInvalidAppSpec, s.Name, raw)
		}
		if slices.Contains(addrs, addr) {
			return nil, fmt.Errorf("%w: service %q dns %q is duplicated", ErrInvalidAppSpec, s.Name, raw)
		}
		addrs = append(addrs, addr)
	}
	return addrs, nil
}

// CanonicalDNS returns dns entries in canonical IP form so spelling-only
// edits compare equal. Unparsable entries are kept for validation to reject.
func CanonicalDNS(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, len(raw))
	for i, entry := range raw {
		out[i] = entry
		if addr, err := netip.ParseAddr(entry); err == nil {
			out[i] = addr.String()
		}
	}
	return out
}

// validateInterfaces checks HTTP/TCP/UDP entries and their port ownership.
func (s *AppService) validateInterfaces() error {
	for i := range s.HTTP {
		if err := s.HTTP[i].validate(s.Name); err != nil {
			return err
		}
	}
	for i := range s.TCP {
		if err := s.TCP[i].validate(s.Name); err != nil {
			return err
		}
	}
	for i := range s.UDP {
		if err := s.UDP[i].validate(s.Name); err != nil {
			return err
		}
	}
	return s.validateInterfacePorts()
}

// validateInterfacePorts rejects one container port claimed by both an
// internal HTTP interface and an externally backed HTTP/TCP interface:
// publication is socket-level, so publishing the port would expose the
// internal listener beyond the private network. Internal ports must also
// be declared at most once, since they carry no host to tell them apart.
func (s *AppService) validateInterfacePorts() error {
	external := map[int]string{}
	for _, h := range s.HTTP {
		if h.IsPublic() {
			external[h.Port] = "http"
		}
	}
	for _, t := range s.TCP {
		external[t.Port] = "tcp"
	}
	seenInternal := map[int]struct{}{}
	for _, h := range s.HTTP {
		if !h.IsInternal() {
			continue
		}
		if kind, ok := external[h.Port]; ok {
			return fmt.Errorf("%w: service %q internal http port %d is also declared by an externally backed %s interface", ErrInvalidAppSpec, s.Name, h.Port, kind)
		}
		if _, ok := seenInternal[h.Port]; ok {
			return fmt.Errorf("%w: service %q internal http port %d is declared more than once", ErrInvalidAppSpec, s.Name, h.Port)
		}
		seenInternal[h.Port] = struct{}{}
	}
	return nil
}

// validateSecrets checks the ENV-key to secret-name map.
func (s *AppService) validateSecrets() error {
	for envKey, secretName := range s.Secrets {
		if err := ValidateEnvKey(envKey); err != nil {
			return fmt.Errorf("%w: service %q secret env key %q: %v", ErrInvalidAppSpec, s.Name, envKey, err)
		}
		if err := ValidateSecretName(secretName); err != nil {
			return fmt.Errorf("%w: service %q secret name %q: %v", ErrInvalidAppSpec, s.Name, secretName, err)
		}
	}
	return s.validateSecretFiles()
}

// validateVolumes checks volume declarations and returns known names.
func (s *AppService) validateVolumes() (map[string]struct{}, error) {
	seenVolumes := map[string]struct{}{}
	for i := range s.Volumes {
		vol := &s.Volumes[i]
		if err := ValidateVolumeName(vol.Name); err != nil {
			return nil, fmt.Errorf("%w: service %q: %v", ErrInvalidAppSpec, s.Name, err)
		}
		if _, ok := seenVolumes[vol.Name]; ok {
			return nil, fmt.Errorf("%w: service %q duplicate volume %q", ErrInvalidAppSpec, s.Name, vol.Name)
		}
		seenVolumes[vol.Name] = struct{}{}
		if !path.IsAbs(vol.Path) || path.Clean(vol.Path) != vol.Path {
			return nil, fmt.Errorf("%w: service %q volume %q path must be absolute and normalized", ErrInvalidAppSpec, s.Name, vol.Name)
		}
		if err := ValidateMountDestination(vol.Path); err != nil {
			return nil, fmt.Errorf("%w: service %q volume %q: %v", ErrInvalidAppSpec, s.Name, vol.Name, err)
		}
	}
	return seenVolumes, nil
}

// validateBinds checks bind names, destinations, duplicates, and volume collisions.
func (s *AppService) validateBinds() error {
	volumePaths := make(map[string]struct{}, len(s.Volumes))
	for _, vol := range s.Volumes {
		volumePaths[vol.Path] = struct{}{}
	}
	seenNames := map[string]struct{}{}
	seenDests := map[string]struct{}{}
	for i := range s.Binds {
		bind := &s.Binds[i]
		if err := ValidateBindName(bind.Name); err != nil {
			return fmt.Errorf("%w: service %q: %v", ErrInvalidAppSpec, s.Name, err)
		}
		if _, ok := seenNames[bind.Name]; ok {
			return fmt.Errorf("%w: service %q duplicate bind name %q", ErrInvalidAppSpec, s.Name, bind.Name)
		}
		seenNames[bind.Name] = struct{}{}
		if err := ValidateBindDestination(bind.Path); err != nil {
			return fmt.Errorf("%w: service %q bind %q: %v", ErrInvalidAppSpec, s.Name, bind.Name, err)
		}
		if _, ok := seenDests[bind.Path]; ok {
			return fmt.Errorf("%w: service %q duplicate bind destination %q", ErrInvalidAppSpec, s.Name, bind.Path)
		}
		seenDests[bind.Path] = struct{}{}
		if _, ok := volumePaths[bind.Path]; ok {
			return fmt.Errorf("%w: service %q bind destination %q collides with a declared volume", ErrInvalidAppSpec, s.Name, bind.Path)
		}
	}
	return nil
}

// validateDevices checks logical device names and duplicates. Authorization
// against administrative policy happens at apply/deploy time, not here:
// the manifest shape stays valid while policy may refuse to serve it.
func (s *AppService) validateDevices() error {
	seen := map[string]struct{}{}
	for _, name := range s.Devices {
		if err := ValidateDeviceName(name); err != nil {
			return fmt.Errorf("%w: service %q: %v", ErrInvalidAppSpec, s.Name, err)
		}
		if _, ok := seen[name]; ok {
			return fmt.Errorf("%w: service %q duplicate device %q", ErrInvalidAppSpec, s.Name, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// validateCapabilities checks logical capability-policy names and
// duplicates. Authorization against administrative policy happens at
// apply/deploy time, not here.
func (s *AppService) validateCapabilities() error {
	seen := map[string]struct{}{}
	for _, name := range s.Capabilities {
		if err := ValidateCapabilityPolicyRef(name); err != nil {
			return fmt.Errorf("%w: service %q: %v", ErrInvalidAppSpec, s.Name, err)
		}
		if _, ok := seen[name]; ok {
			return fmt.Errorf("%w: service %q duplicate capability %q", ErrInvalidAppSpec, s.Name, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// validateDatabases checks database declarations and backup references.
func (s *AppService) validateDatabases(seenVolumes map[string]struct{}) error {
	seenDBs := map[string]struct{}{}
	for i := range s.Databases {
		db := &s.Databases[i]
		if strings.TrimSpace(db.Name) == "" {
			return fmt.Errorf("%w: service %q database name must not be empty", ErrInvalidAppSpec, s.Name)
		}
		if _, ok := seenDBs[db.Name]; ok {
			return fmt.Errorf("%w: service %q duplicate database %q", ErrInvalidAppSpec, s.Name, db.Name)
		}
		seenDBs[db.Name] = struct{}{}
		if db.Type != AppDBPostgres {
			return fmt.Errorf("%w: service %q database %q type must be postgres", ErrInvalidAppSpec, s.Name, db.Name)
		}
		if _, ok := appBackupSchedules[db.Schedule]; !ok {
			return fmt.Errorf("%w: service %q database %q schedule must be hourly|daily|weekly|monthly", ErrInvalidAppSpec, s.Name, db.Name)
		}
	}
	for _, ref := range s.Backup.Postgres {
		if _, ok := seenDBs[ref]; !ok {
			return fmt.Errorf("%w: service %q backup references unknown database %q", ErrInvalidAppSpec, s.Name, ref)
		}
	}
	for _, ref := range s.Backup.Volume {
		if _, ok := seenVolumes[ref]; !ok {
			return fmt.Errorf("%w: service %q backup references unknown volume %q", ErrInvalidAppSpec, s.Name, ref)
		}
	}
	return nil
}

// validate checks readiness rules including UDP restrictions and port selection.
func (r AppReadiness) validate(svc *AppService) error {
	if err := r.validateType(svc); err != nil {
		return err
	}
	if r.Timeout < AppMinReadinessTimeout || r.Timeout > AppMaxReadinessTimeout {
		return fmt.Errorf("%w: service %q readiness timeout must be within [1s, 10m]", ErrInvalidAppSpec, svc.Name)
	}
	return nil
}

// validateType checks the type-specific readiness constraints.
func (r AppReadiness) validateType(svc *AppService) error {
	switch r.Type {
	case "", AppReadinessNone:
		if r.Path != "" || r.Contains != "" || r.Port != 0 {
			return fmt.Errorf("%w: service %q readiness none takes no path/contains/port", ErrInvalidAppSpec, svc.Name)
		}
		return nil
	case AppReadinessTCP, AppReadinessHTTP:
		return r.validateL4(svc)
	case AppReadinessLog:
		if strings.TrimSpace(r.Path) == "" || strings.TrimSpace(r.Contains) == "" {
			return fmt.Errorf("%w: service %q log readiness requires path and contains", ErrInvalidAppSpec, svc.Name)
		}
		return nil
	default:
		return fmt.Errorf("%w: service %q readiness type must be none|tcp|http|log", ErrInvalidAppSpec, svc.Name)
	}
}

// validateL4 checks TCP/HTTP readiness including UDP exclusion and port selection.
func (r AppReadiness) validateL4(svc *AppService) error {
	if hasUDPOnly(svc) {
		return fmt.Errorf("%w: service %q with UDP-only interfaces must use none or log readiness", ErrInvalidAppSpec, svc.Name)
	}
	if r.Port == 0 && readinessPortRequired(svc) {
		return fmt.Errorf("%w: service %q interfaces do not select one readiness port, readiness.port is required", ErrInvalidAppSpec, svc.Name)
	}
	if r.Port != 0 && !hasTCPContainerPort(svc, r.Port) {
		return fmt.Errorf("%w: service %q readiness.port %d matches no declared container port", ErrInvalidAppSpec, svc.Name, r.Port)
	}
	if r.Type == AppReadinessHTTP {
		if err := ValidateReadinessPath(r.Path); err != nil {
			return fmt.Errorf("%w: service %q: %s", ErrInvalidAppSpec, svc.Name, err)
		}
	}
	return nil
}

// ValidateReadinessPath requires an origin-form request path: a single
// leading slash, no scheme or authority, and no control characters. The
// path is appended to an immutable loopback URL, so rejecting everything
// that could be read as a different authority keeps the probe on the
// declared backend. Surrounding whitespace is rejected rather than
// trimmed: the stored path is used verbatim, and a silently trimmed probe
// would target a different path than the manifest declares.
func ValidateReadinessPath(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("http readiness requires path")
	}
	if path != strings.TrimSpace(path) {
		return fmt.Errorf("http readiness path must not have leading or trailing whitespace")
	}
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return fmt.Errorf("http readiness path must be an origin-form path beginning with one slash")
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("http readiness path must not contain control characters")
		}
	}
	return nil
}

// hasUDPOnly reports services with UDP interfaces and no TCP/HTTP interface.
func hasUDPOnly(svc *AppService) bool {
	if len(svc.UDP) == 0 {
		return false
	}
	return len(svc.HTTP) == 0 && len(svc.TCP) == 0
}

// readinessPortRequired reports whether an omitted readiness.port leaves
// the probe target ambiguous. One effective-public HTTP port stays
// selectable even when internal HTTP interfaces are also declared, and a
// lone TCP-capable interface selects itself. Several public HTTP ports, any
// mix of TCP and HTTP, or several TCP interfaces must name it explicitly.
func readinessPortRequired(svc *AppService) bool {
	if _, ok := singleEffectivePublicHTTPPort(svc); ok {
		return false
	}
	return countTCPInterfaces(svc) > 1
}

// singleEffectivePublicHTTPPort returns the only distinct effective-public
// HTTP container port when the service declares at least one and no TCP
// interface. Internal HTTP interfaces never contribute: they are not
// reachable through a host publication, so they cannot make the public
// backend ambiguous.
func singleEffectivePublicHTTPPort(svc *AppService) (int, bool) {
	if len(svc.TCP) > 0 {
		return 0, false
	}
	port := 0
	for _, h := range svc.HTTP {
		if !h.IsPublic() {
			continue
		}
		if port != 0 && port != h.Port {
			return 0, false
		}
		port = h.Port
	}
	if port == 0 {
		return 0, false
	}
	return port, true
}

// countTCPInterfaces counts http/tcp container ports.
func countTCPInterfaces(svc *AppService) int {
	return len(svc.HTTP) + len(svc.TCP)
}

// hasTCPContainerPort checks readiness.port against declared ports.
func hasTCPContainerPort(svc *AppService, port int) bool {
	for _, h := range svc.HTTP {
		if h.Port == port {
			return true
		}
	}
	for _, t := range svc.TCP {
		if t.Port == port {
			return true
		}
	}
	return false
}

// validate checks one HTTP interface against its visibility. Public
// interfaces keep the historical host/TLS rules; internal interfaces are
// private-network only and must not claim a host or a TLS mode.
func (h AppHTTPInterface) validate(service string) error {
	switch h.EffectiveVisibility() {
	case AppVisibilityPublic:
		if h.Host == "" {
			return fmt.Errorf("%w: service %q http host is required", ErrInvalidAppSpec, service)
		}
		if _, ok := CanonicalRouteDomain(h.Host); !ok {
			return fmt.Errorf("%w: service %q http host %q is not a valid public hostname", ErrInvalidAppSpec, service, h.Host)
		}
		if h.Port < 1 || h.Port > 65535 {
			return fmt.Errorf("%w: service %q http port must be 1-65535", ErrInvalidAppSpec, service)
		}
		switch h.TLS {
		case AppTLSAuto, AppTLSAlways, AppTLSNever:
		default:
			return fmt.Errorf("%w: service %q http tls must be auto|always|never", ErrInvalidAppSpec, service)
		}
	case AppVisibilityInternal:
		if h.Host != "" {
			return fmt.Errorf("%w: service %q internal http interface must not declare host", ErrInvalidAppSpec, service)
		}
		if h.TLS != "" {
			return fmt.Errorf("%w: service %q internal http interface must not declare tls", ErrInvalidAppSpec, service)
		}
		if h.Port < 1 || h.Port > 65535 {
			return fmt.Errorf("%w: service %q http port must be 1-65535", ErrInvalidAppSpec, service)
		}
	default:
		return fmt.Errorf("%w: service %q http visibility must be public|internal", ErrInvalidAppSpec, service)
	}
	return nil
}

// validate checks one TCP interface.
func (t AppTCPInterface) validate(service string) error {
	if strings.TrimSpace(t.Entrypoint) == "" {
		return fmt.Errorf("%w: service %q tcp entrypoint is required", ErrInvalidAppSpec, service)
	}
	if t.Port < 1 || t.Port > 65535 {
		return fmt.Errorf("%w: service %q tcp port must be 1-65535", ErrInvalidAppSpec, service)
	}
	if _, _, err := ParsePublish(t.Publish); err != nil {
		return fmt.Errorf("%w: service %q tcp: %v", ErrInvalidAppSpec, service, err)
	}
	return nil
}

// validate checks one UDP interface.
func (u AppUDPInterface) validate(service string) error {
	if strings.TrimSpace(u.Entrypoint) == "" {
		return fmt.Errorf("%w: service %q udp entrypoint is required", ErrInvalidAppSpec, service)
	}
	if u.Port < 1 || u.Port > 65535 {
		return fmt.Errorf("%w: service %q udp port must be 1-65535", ErrInvalidAppSpec, service)
	}
	if _, _, err := ParsePublish(u.Publish); err != nil {
		return fmt.Errorf("%w: service %q udp: %v", ErrInvalidAppSpec, service, err)
	}
	return nil
}

// validate checks one shared-network declaration.
func (n AppSharedNetwork) validate(s AppSpec) error {
	if strings.TrimSpace(n.Network) == "" {
		return fmt.Errorf("%w: shared network name must not be empty", ErrInvalidAppSpec)
	}
	if len(n.Services) == 0 {
		return fmt.Errorf("%w: shared network %q must list at least one service", ErrInvalidAppSpec, n.Network)
	}
	seen := map[string]struct{}{}
	for _, name := range n.Services {
		if _, ok := seen[name]; ok {
			return fmt.Errorf("%w: shared network %q duplicate service %q", ErrInvalidAppSpec, n.Network, name)
		}
		seen[name] = struct{}{}
		found := false
		for _, svc := range s.Services {
			if svc.Name == name {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%w: shared network %q references unknown service %q", ErrInvalidAppSpec, n.Network, name)
		}
	}
	return n.validateAliases(s)
}

// validateAliases checks the declared aliases of one membership.
func (n AppSharedNetwork) validateAliases(s AppSpec) error {
	if len(n.Aliases) > 0 && len(n.Services) > 1 {
		return fmt.Errorf("%w: shared network %q aliases need a membership with one service, got %d", ErrInvalidAppSpec, n.Network, len(n.Services))
	}
	seen := map[string]struct{}{}
	for _, alias := range n.Aliases {
		if !dnsLabelPattern.MatchString(alias) {
			return fmt.Errorf("%w: shared network %q alias %q must be a DNS label", ErrInvalidAppSpec, n.Network, alias)
		}
		if strings.Contains(alias, "--") {
			return fmt.Errorf("%w: shared network %q alias %q must not contain -- (reserved for generated names)", ErrInvalidAppSpec, n.Network, alias)
		}
		if slices.ContainsFunc(s.Services, func(svc AppService) bool {
			return svc.Name == alias && !slices.Contains(n.Services, svc.Name)
		}) {
			return fmt.Errorf("%w: shared network %q alias %q is the name of another service", ErrInvalidAppSpec, n.Network, alias)
		}
		if _, ok := seen[alias]; ok {
			return fmt.Errorf("%w: shared network %q duplicate alias %q", ErrInvalidAppSpec, n.Network, alias)
		}
		seen[alias] = struct{}{}
	}
	return nil
}

// AppDiff describes normalized differences between desired and effective specs.
type AppDiff struct {
	Added   []string
	Removed []string
	Changed []string
}

// DiffAppSpec returns a deterministic, stably sorted diff.
// It carries no secret values: only secret PATHS appear.
func DiffAppSpec(desired, effective AppSpec) AppDiff {
	diff := AppDiff{}
	desiredServices := map[string]AppService{}
	for _, svc := range desired.Services {
		desiredServices[svc.Name] = svc
	}
	effectiveServices := map[string]AppService{}
	for _, svc := range effective.Services {
		effectiveServices[svc.Name] = svc
	}
	for name := range desiredServices {
		if _, ok := effectiveServices[name]; !ok {
			diff.Added = append(diff.Added, "service/"+name)
		}
	}
	for name := range effectiveServices {
		if _, ok := desiredServices[name]; !ok {
			diff.Removed = append(diff.Removed, "service/"+name)
		}
	}
	for name, desiredSvc := range desiredServices {
		effectiveSvc, ok := effectiveServices[name]
		if !ok {
			continue
		}
		diff.Changed = append(diff.Changed, diffService(name, desiredSvc, effectiveSvc)...)
	}
	diff.Changed = append(diff.Changed, diffEnvKeys("env/", desired.Env, effective.Env)...)
	diff.Changed = append(diff.Changed, diffNetworks(desired.Networks, effective.Networks)...)
	sort.Strings(diff.Added)
	sort.Strings(diff.Removed)
	sort.Strings(diff.Changed)
	return diff
}

func diffNetworks(desired, effective []AppSharedNetwork) []string {
	desiredByName := make(map[string]AppSharedNetwork, len(desired))
	for _, network := range desired {
		desiredByName[network.Network] = network
	}
	effectiveByName := make(map[string]AppSharedNetwork, len(effective))
	for _, network := range effective {
		effectiveByName[network.Network] = network
	}

	var changed []string
	for name, network := range desiredByName {
		previous, ok := effectiveByName[name]
		switch {
		case !ok:
			changed = append(changed, "network/"+name+"/added")
		case !equalStringSets(network.Services, previous.Services):
			changed = append(changed, "network/"+name+"/services")
		case !equalStringSets(network.Aliases, previous.Aliases):
			changed = append(changed, "network/"+name+"/aliases")
		}
	}
	for name := range effectiveByName {
		if _, ok := desiredByName[name]; !ok {
			changed = append(changed, "network/"+name+"/removed")
		}
	}
	return changed
}

func equalStringSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, value := range a {
		counts[value]++
	}
	for _, value := range b {
		counts[value]--
		if counts[value] < 0 {
			return false
		}
	}
	return true
}

// SameAppService reports whether two service specs are equal under the
// same normalized comparison DiffAppSpec uses.
func SameAppService(a, b AppService) bool {
	return len(diffService(a.Name, a, b)) == 0
}

// SameAppServiceRuntime reports whether two service specs describe the same
// running container. It is SameAppService minus the settings that never reach
// the container: backup declarations only select backup targets, so a
// backup-only change must not force a replacement. DiffAppSpec keeps
// reporting those changes.
func SameAppServiceRuntime(a, b AppService) bool {
	a.Backup, b.Backup = AppBackup{}, AppBackup{}
	return SameAppService(a, b)
}

// diffService compares two services field by field.
func diffService(name string, desired, effective AppService) []string {
	var changed []string
	if desired.Image != effective.Image {
		changed = append(changed, "service/"+name+"/image")
	}
	if strings.Join(desired.Command, "\x00") != strings.Join(effective.Command, "\x00") {
		changed = append(changed, "service/"+name+"/command")
	}
	if desired.Resources != effective.Resources {
		changed = append(changed, "service/"+name+"/resources")
	}
	if desired.StopGrace != effective.StopGrace {
		changed = append(changed, "service/"+name+"/stop_grace")
	}
	if !slices.Equal(desired.DNS, effective.DNS) || !slices.Equal(desired.DNSOptions, effective.DNSOptions) {
		changed = append(changed, "service/"+name+"/dns")
	}
	if desired.Readiness != effective.Readiness {
		changed = append(changed, "service/"+name+"/readiness")
	}
	if len(desired.HTTP) != len(effective.HTTP) || len(desired.TCP) != len(effective.TCP) ||
		len(desired.UDP) != len(effective.UDP) {
		changed = append(changed, "service/"+name+"/interfaces")
	} else if interfacesChanged(desired, effective) {
		changed = append(changed, "service/"+name+"/interfaces")
	}
	changed = append(changed, diffEnvKeys("service/"+name+"/env/", desired.Env, effective.Env)...)
	changed = appendSecretChanges(changed, desired, effective)
	if !equalVolumes(desired.Volumes, effective.Volumes) {
		changed = append(changed, "service/"+name+"/volumes")
	}
	if !equalBinds(desired.Binds, effective.Binds) {
		changed = append(changed, "service/"+name+"/binds")
	}
	changed = appendDeviceChanges(changed, name, desired.Devices, effective.Devices)
	changed = appendCapabilityChanges(changed, name, desired.Capabilities, effective.Capabilities)
	return appendOperationChanges(changed, name, desired, effective)
}

// appendOperationChanges compares the operational (non-runtime) service
// settings: databases, backups, and telemetry.
func appendOperationChanges(changed []string, name string, desired, effective AppService) []string {
	if !reflect.DeepEqual(desired.Databases, effective.Databases) {
		changed = append(changed, "service/"+name+"/databases")
	}
	if !reflect.DeepEqual(desired.Backup, effective.Backup) {
		changed = append(changed, "service/"+name+"/backup")
	}
	if desired.LogExportDisabled != effective.LogExportDisabled {
		changed = append(changed, "service/"+name+"/telemetry")
	}
	return changed
}

// appendSecretChanges appends sorted secret path changes when the secret
// names or their delivery modes differ.
func appendSecretChanges(changed []string, desired, effective AppService) []string {
	return append(changed, slices.Sorted(maps.Keys(secretPathChanges(desired, effective)))...)
}

// secretPathChanges lists secret PATH changes (never values). A key whose
// delivery mode (env or file) changed counts as changed.
func secretPathChanges(desired, effective AppService) map[string]struct{} {
	paths := map[string]struct{}{}
	for envKey, secretName := range desired.Secrets {
		if effective.Secrets[envKey] != secretName || desired.SecretAsFile(envKey) != effective.SecretAsFile(envKey) {
			paths["service/"+desired.Name+"/secret/"+secretName] = struct{}{}
		}
	}
	for envKey, secretName := range effective.Secrets {
		if desired.Secrets[envKey] != secretName || desired.SecretAsFile(envKey) != effective.SecretAsFile(envKey) {
			paths["service/"+effective.Name+"/secret/"+secretName] = struct{}{}
		}
	}
	return paths
}

// interfacesChanged compares interface slices.
func interfacesChanged(desired, effective AppService) bool {
	for i := range desired.HTTP {
		if !httpInterfacesEqual(desired.HTTP[i], effective.HTTP[i]) {
			return true
		}
	}
	for i := range desired.TCP {
		if desired.TCP[i] != effective.TCP[i] {
			return true
		}
	}
	for i := range desired.UDP {
		if desired.UDP[i] != effective.UDP[i] {
			return true
		}
	}
	return false
}

// httpInterfacesEqual compares two HTTP interfaces with visibility
// normalized. State written before the field existed reads as the zero
// value and must equal an explicit public, while a real public/internal
// flip is still a change.
func httpInterfacesEqual(a, b AppHTTPInterface) bool {
	if a.EffectiveVisibility() != b.EffectiveVisibility() {
		return false
	}
	a.Visibility, b.Visibility = "", ""
	return a == b
}

// diffEnvKeys returns prefix+KEY for every key added, removed, or changed
// between two env maps. Only key names appear, never values.
func diffEnvKeys(prefix string, desired, effective map[string]string) []string {
	var changed []string
	for key, value := range desired {
		if previous, ok := effective[key]; !ok || previous != value {
			changed = append(changed, prefix+key)
		}
	}
	for key := range effective {
		if _, ok := desired[key]; !ok {
			changed = append(changed, prefix+key)
		}
	}
	sort.Strings(changed)
	return changed
}

// ActiveAppSpec rebuilds the effective AppSpec view of ACTIVE for diffing.
// ACTIVE stores per-service specs but not the app-level [env], so
// revisionEnv returns the app env of the revision a service was activated
// from (nil when that revision is gone). When services run from different
// revisions, every key that is stale in any of them is reported, so a diff
// never hides a service still running a stale app env.
func ActiveAppSpec(
	active AppActive,
	desiredEnv map[string]string,
	revisionEnv func(revision string) (map[string]string, error),
) (AppSpec, error) {
	spec := AppSpec{Name: active.App, Env: map[string]string{}, Networks: append([]AppSharedNetwork(nil), active.Networks...)}
	names := slices.Sorted(maps.Keys(active.Services))
	for _, name := range names {
		svc := active.Services[name].Spec
		svc.Name = name
		spec.Services = append(spec.Services, svc)
	}
	if len(names) == 0 {
		return spec, nil
	}
	spec.Env = maps.Clone(desiredEnv)
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	checked := map[string]struct{}{}
	for _, name := range names {
		revision := active.Services[name].EffectiveRevision
		if _, done := checked[revision]; done {
			continue
		}
		checked[revision] = struct{}{}
		var env map[string]string
		if revision != "" {
			var err error
			if env, err = revisionEnv(revision); err != nil {
				return AppSpec{}, err
			}
		}
		mergeStaleEnv(spec.Env, desiredEnv, env)
	}
	return spec, nil
}

// mergeStaleEnv folds one running env into effective, which starts as a
// copy of desired. Every key whose running value differs from desired is
// overwritten (or deleted when not running), so it stays different from
// desired once any revision marks it stale; matching keys are untouched.
func mergeStaleEnv(effective, desired, running map[string]string) {
	for key, value := range desired {
		if runningValue, ok := running[key]; !ok {
			delete(effective, key)
		} else if runningValue != value {
			effective[key] = runningValue
		}
	}
	for key, value := range running {
		if _, ok := desired[key]; !ok {
			effective[key] = value
		}
	}
}

// equalVolumes compares volume slices by value.
func equalVolumes(a, b []AppVolume) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// equalBinds compares bind slices by value.
func equalBinds(a, b []AppBind) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// equalDevices compares device slices as sets: reorder-only input is a
// no-op, while add/remove reshuffles the sorted comparison.
func equalDevices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sortedA := slices.Sorted(slices.Values(a))
	sortedB := slices.Sorted(slices.Values(b))
	return slices.Equal(sortedA, sortedB)
}

// appendDeviceChanges appends the service devices diff entry when the
// device sets differ. Split from diffService to keep its complexity
// within budget.
func appendDeviceChanges(changed []string, name string, desired, effective []string) []string {
	if !equalDevices(desired, effective) {
		changed = append(changed, "service/"+name+"/devices")
	}
	return changed
}

// appendCapabilityChanges appends the service capabilities diff entry when
// the capability-policy name sets differ. Like devices, the slices compare
// as sets: reorder-only input is a no-op.
func appendCapabilityChanges(changed []string, name string, desired, effective []string) []string {
	if !equalDevices(desired, effective) {
		changed = append(changed, "service/"+name+"/capabilities")
	}
	return changed
}

// AppSpecConverged reports whether every effective service of active equals
// its desired service semantically, independent of the revision identifiers
// that activated each service. Service sets, service specs, and shared
// networks are compared first without reading any revision; the app env of
// each effective revision is read through revisionEnv only when the structure
// already matches.
func AppSpecConverged(desired AppSpec, active AppActive, revisionEnv func(string) (map[string]string, error)) (bool, error) {
	structural, err := ActiveAppSpec(active, desired.Env, func(string) (map[string]string, error) { return desired.Env, nil })
	if err != nil {
		return false, err
	}
	if !emptyDiff(DiffAppSpec(desired, structural)) {
		return false, nil
	}
	effective, err := ActiveAppSpec(active, desired.Env, revisionEnv)
	if err != nil {
		return false, err
	}
	return emptyDiff(DiffAppSpec(desired, effective)), nil
}

func emptyDiff(diff AppDiff) bool {
	return len(diff.Added) == 0 && len(diff.Removed) == 0 && len(diff.Changed) == 0
}
