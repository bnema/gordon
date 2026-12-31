// Package domain contains pure business types without external dependencies.
// These types are used throughout the application and have no tags or framework dependencies.
package domain

import (
	"net/netip"
	"time"
)

// Container represents a running container in the system.
type Container struct {
	ID           string
	Image        string
	ImageID      string // Docker image ID (sha256 digest) used to detect redundant deploys
	Name         string
	Hostname     string // hostname the container was created with
	Status       string
	ExitCode     int
	Ports        []int
	Labels       map[string]string
	VolumeMounts []ContainerVolumeMount
	Created      time.Time
	// StartedAt is the start timestamp of the current execution. Zero
	// when the container never started or the runtime reports none.
	// Readiness scoping uses it so log markers from a previous
	// execution of the same container ID cannot satisfy a probe.
	StartedAt time.Time
	// Env is the container's KEY=value environment as created. It may hold
	// secret values: compare it in memory only, never persist or log it.
	Env []string
	// CapAdd is the container's configured capability add set as reported
	// by the engine (names may carry a CAP_ prefix). Nil when the engine
	// reports none. Reuse paths compare it with the current authorization.
	CapAdd []string
	// Configured resource limits and root filesystem mode, zero when unset.
	MemoryLimit    int64
	MemorySwap     int64
	NanoCPUs       int64
	PidsLimit      int64
	ReadOnlyRootFS bool
}

// ContainerVolumeMount describes a mounted volume-like resource on a container.
type ContainerVolumeMount struct {
	Name        string
	Type        string
	Source      string
	Destination string
	ReadOnly    bool
}

// NetworkInfo represents network configuration and state.
type NetworkInfo struct {
	ID         string
	Name       string
	Driver     string
	Containers []string
	Labels     map[string]string
	// Internal reports that the network blocks external egress.
	Internal bool
}

// NetworkConfig holds options for creating a container network.
type NetworkConfig struct {
	Driver   string
	Internal bool
	Labels   map[string]string
}

// Attachment represents an attached service container.
type Attachment struct {
	Name        string
	Image       string
	ContainerID string
	Status      string
	Network     string
	Ports       []int
}

// RouteInfo combines route configuration with runtime state.
type RouteInfo struct {
	Domain          string
	Image           string
	ContainerID     string
	ContainerStatus string
	Network         string
	Attachments     []Attachment
}

// ContainerPortPublish describes an explicit host port binding for a container port.
type ContainerPortPublish struct {
	HostIP        string
	HostPort      int
	ContainerPort int
	Protocol      NetworkProtocol
}

// ContainerBackendPort identifies one protocol-specific container port
// for grouped backend-bind inspection.
type ContainerBackendPort struct {
	ContainerPort int
	Protocol      NetworkProtocol
}

// ContainerBackendBind is an observed protocol-specific host binding.
type ContainerBackendBind struct {
	ContainerPort int
	HostPort      int
	Protocol      NetworkProtocol
}

// ContainerBind is one ephemeral host bind mount for a container. Source is a
// resolved host path produced by administrative policy: it is never persisted
// and never logged by the runtime adapter. Destination is the container path.
type ContainerBind struct {
	Name        string
	Source      string
	Destination string
	ReadOnly    bool
}

// ContainerConfig holds configuration for creating a container.
type ContainerConfig struct {
	Image           string
	Name            string
	Env             []string
	Ports           []int
	PortPublishes   []ContainerPortPublish
	Labels          map[string]string
	WorkingDir      string
	Cmd             []string
	Entrypoint      []string
	AutoRemove      bool
	RestartPolicy   string
	Volumes         map[string]string // map[containerPath]volumeName
	ReadOnlyVolumes map[string]string // containerPath -> volumeName (mounted read-only)
	Binds           []ContainerBind   // ephemeral resolved host binds, keyed by destination
	// CDIDevices holds explicit CDI device IDs resolved from administrative
	// device policy at activation time. It is ephemeral like Binds: never
	// persisted, never logged by the runtime adapter.
	CDIDevices []string // ephemeral resolved CDI IDs, encoded as one native CDI DeviceRequest
	// AddedCapabilities holds Linux capabilities resolved from
	// administrative capability policy at activation time. It is ephemeral
	// like CDIDevices: never persisted. The runtime adds them on top of the
	// base capability set (default or CapAdd) and never alters CapDrop.
	AddedCapabilities []string
	NetworkMode       string       // Network to join
	Hostname          string       // Container hostname for DNS
	Aliases           []string     // Additional network aliases
	DNS               []netip.Addr // Upstream resolver servers (nil = runtime default)
	DNSOptions        []string     // resolv.conf options (nil = runtime default)
	MemoryLimit       int64        // Memory limit in bytes (0 = no limit)
	MemorySwap        int64        // Total memory plus swap in bytes (0 = runtime default)
	NanoCPUs          int64        // CPU quota in nanoseconds (1e9 = 1 core, 0 = no limit)
	PidsLimit         int64        // Max number of PIDs (0 = no limit)
	ReadOnlyRootFS    bool         // Mount container root filesystem read-only
	User              string       // User to run as
	CapDrop           []string     // Linux capabilities to drop; nil uses runtime compat defaults
	CapAdd            []string     // Linux capabilities to add; nil uses runtime compat defaults
}

// ContainerStatus represents the current state of a container.
type ContainerStatus string

const (
	ContainerStatusRunning    ContainerStatus = "running"
	ContainerStatusStopped    ContainerStatus = "stopped"
	ContainerStatusCreated    ContainerStatus = "created"
	ContainerStatusExited     ContainerStatus = "exited"
	ContainerStatusPaused     ContainerStatus = "paused"
	ContainerStatusRestarting ContainerStatus = "restarting"
	ContainerStatusRemoving   ContainerStatus = "removing"
	ContainerStatusDead       ContainerStatus = "dead"
	ContainerStatusUnknown    ContainerStatus = "unknown"
)

// RestartPolicy is the native runtime restart policy name.
// Keep the string alias compatible with existing container configurations.
type RestartPolicy = string

const (
	RestartPolicyAlways = "always"
)
