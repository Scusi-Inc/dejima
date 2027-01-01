package runtime

import (
	"context"
	"io"
	"net"
)

// ContainerStatus is a coarse-grained state from the runtime's perspective.
type ContainerStatus string

const (
	StatusMissing ContainerStatus = "missing"
	StatusCreated ContainerStatus = "created"
	StatusRunning ContainerStatus = "running"
	StatusStopped ContainerStatus = "stopped"
	StatusExited  ContainerStatus = "exited"
	StatusErrored ContainerStatus = "errored"
)

// CreateRequest describes a container to be created.
type CreateRequest struct {
	Name        string
	Image       string
	Env         map[string]string
	Volumes     []VolumeMount // named volumes
	BindMounts  []BindMount   // host path → container path (read-only by default in M1)
	Command     []string      // override entrypoint command (optional)
	Labels      map[string]string
	Memory      string // e.g. "4G" → --memory
	CPUs        string // e.g. "2.0" → --cpus
	StorageSize string // e.g. "20G" → --storage-opt size=
	// OOMScoreAdj biases the kernel OOM killer (−1000…+1000, higher = killed
	// first) → --oom-score-adj. nil = don't pass the flag (kernel default).
	OOMScoreAdj *int
	Network     string // user-defined bridge network name (empty = default)
	// ExtraHosts are "host:ip" entries added with --add-host. Used to give the
	// container a route to the daemon's host-internal listener (the in-island
	// autonomy/telemetry path), e.g. "host.docker.internal:host-gateway".
	ExtraHosts []string
}

// VolumeMount represents a named-volume mount.
type VolumeMount struct {
	Name   string
	Target string
}

// BindMount represents a host-directory bind mount.
type BindMount struct {
	HostPath      string
	ContainerPath string
	ReadOnly      bool
}

// Stats holds a snapshot of a container's resource usage.
type Stats struct {
	MemoryUsageBytes uint64
	MemoryLimitBytes uint64
	CPUPercent       float64
}

// Health holds crash-relevant facts from a container inspect. These can't be
// derived by a remote client (they require engine access), so the daemon
// surfaces them for monitoring/dashboards.
type Health struct {
	OOMKilled    bool // last run was killed by the OOM killer (hit its memory cap)
	RestartCount int  // cumulative restarts under the restart policy
	ExitCode     int  // last exit code (0 if running or never exited)
}

// Runtime is the backend abstraction over a container engine.
type Runtime interface {
	// EnsureVolume creates a volume if it doesn't exist. Idempotent.
	EnsureVolume(ctx context.Context, name string) error

	// RemoveVolume deletes a volume. Errors if missing unless force=true.
	RemoveVolume(ctx context.Context, name string, force bool) error

	// CopyVolumeData copies the contents of volume src into volume dst (via a
	// throwaway container running `cp -a`, src mounted read-only). image must
	// provide sh + cp. Used to clone an island's workspace and home volumes.
	CopyVolumeData(ctx context.Context, src, dst, image string) error

	// EnsureNetwork creates a user-defined bridge network if it doesn't exist.
	// Idempotent. The network isolates containers from other networks while
	// retaining outbound internet access via Docker's NAT.
	EnsureNetwork(ctx context.Context, name string) error

	// RemoveNetwork deletes a network. Tolerates missing.
	RemoveNetwork(ctx context.Context, name string) error

	// Stats returns the container's current resource usage. Returns zero-valued
	// stats if the container is not running or stats are unavailable.
	Stats(ctx context.Context, name string) (Stats, error)

	// StatsAll returns current resource usage for every running container in
	// one engine query, keyed by container name. One `docker stats` sampling
	// interval (~2s) covers any number of containers — callers serving lists
	// must use this instead of per-container Stats calls.
	StatsAll(ctx context.Context) (map[string]Stats, error)

	// VolumeSizes returns the on-disk size in bytes of every volume in one
	// engine query, keyed by volume name. Slower than StatsAll and reads 0 on
	// storage drivers that don't report volume size, so callers should poll it
	// sparingly and treat 0 as "unknown".
	VolumeSizes(ctx context.Context) (map[string]int64, error)

	// CreateContainer creates and starts a container. Returns the container ID.
	CreateContainer(ctx context.Context, req CreateRequest) (string, error)

	// UpdateResources applies resource changes to a running container without
	// recreating it. memory is "" to leave unchanged.
	//
	// cpus is a POINTER because "leave it alone" and "remove the cap" are
	// different instructions and one empty string cannot say both. nil skips
	// the flag; "" means unlimited. Without that distinction an operator who
	// capped an island at 2 cores could never get back to uncapped without
	// recreating the container.
	//
	// (OOM-score-adj has no live update — it's set at create, so a priority
	// change needs a recreate.)
	UpdateResources(ctx context.Context, name, memory string, cpus *string) error

	// StopContainer gracefully stops a running container.
	StopContainer(ctx context.Context, name string) error

	// StartContainer starts a stopped container.
	StartContainer(ctx context.Context, name string) error

	// RemoveContainer removes a container (must be stopped unless force=true).
	RemoveContainer(ctx context.Context, name string, force bool) error

	// Status returns the container's current status.
	Status(ctx context.Context, name string) (ContainerStatus, error)

	// ContainerMounts returns the container paths currently mounted into the
	// named container (bind mounts and volumes alike, by destination).
	//
	// Unlike Inspect, a failure here is deliberately NOT swallowed into a zero
	// value. Callers use this to answer "is this credential actually mounted",
	// and an empty list is the answer "nothing is mounted" — a very different
	// statement from "I could not look". Collapsing the second into the first is
	// how a surface comes to report containment it never verified.
	ContainerMounts(ctx context.Context, name string) ([]string, error)

	// ContainerReapsOrphans reports whether the container was created with an
	// init process as PID 1 — the thing that reaps a process whose parent exited
	// before it did.
	//
	// This is a create-time property and cannot be changed on a running
	// container, so an island created before --init was passed keeps leaking
	// zombies for its whole life while the daemon's code says it passes --init.
	// That divergence is invisible from anywhere except the container itself,
	// which is why it is asked of the runtime rather than inferred from the
	// record.
	//
	// Like ContainerMounts and unlike Inspect, a failure is returned rather than
	// flattened to false: "no init" and "couldn't look" are different answers and
	// only one of them is a problem to report.
	ContainerReapsOrphans(ctx context.Context, name string) (bool, error)

	// DialContainerPort opens a connection to host:port INSIDE the named
	// container. A framework gateway binds the container's loopback, which is
	// unreachable from the host by any ordinary dial — not 127.0.0.1 (that is the
	// host's own), and not the bridge address (nothing is bound there).
	//
	// ctx bounds the dial, not the connection: an http.Transport pools a conn past
	// the request that opened it, and a websocket outlives every request context.
	DialContainerPort(ctx context.Context, name, host string, port int) (net.Conn, error)

	// Inspect returns crash-relevant health facts (OOM, restarts, exit code).
	// Returns a zero Health if the container is missing or unavailable.
	Inspect(ctx context.Context, name string) (Health, error)

	// Exec runs a command inside a running container, returning stdout/stderr and exit code.
	Exec(ctx context.Context, name string, cmd []string) (stdout, stderr string, exitCode int, err error)

	// ExecStream runs a command inside a running container and streams its
	// combined stdout/stderr until the command exits or ctx is canceled. Used
	// for following a per-agent log file (`tail -f`).
	ExecStream(ctx context.Context, name string, cmd []string) (io.ReadCloser, error)

	// ImageExists reports whether the runtime has the named image locally.
	ImageExists(ctx context.Context, image string) (bool, error)

	// ImageID returns the immutable id of the image a TAG currently points at,
	// and ContainerImageID the id of the image a CONTAINER was actually created
	// from. Comparing the two is the only honest way to ask "is this container
	// running the current image?" — a tag is a moving pointer, so a container and
	// `dejima/island:latest` can both be "latest" and be different images.
	//
	// Like ContainerMounts and unlike Inspect, a failure is RETURNED rather than
	// flattened to an empty string: "these differ" and "I could not look" are
	// different answers, and reporting the second as the first would put a
	// spurious upgrade prompt on screen.
	ImageID(ctx context.Context, image string) (string, error)
	ContainerImageID(ctx context.Context, name string) (string, error)

	// BuildImage builds tag from the build context at contextDir (dockerfile
	// is relative to it), streaming combined build output. A failed build
	// surfaces as a non-EOF error from the stream's final Read.
	//
	// buildArgs (may be nil) become --build-arg flags. They are not merely
	// configuration: an ARG whose value changes invalidates the layer that
	// consumes it, which is the only thing that makes a rebuild pick up new
	// content for a step whose inputs the Dockerfile resolves at build time.
	BuildImage(ctx context.Context, contextDir, dockerfile, tag string, buildArgs map[string]string) (io.ReadCloser, error)

	// CopyToContainer copies a file or directory from host to container path.
	CopyToContainer(ctx context.Context, name, hostPath, containerPath string) error

	// CopyFromContainer copies a file or directory from container to host path.
	CopyFromContainer(ctx context.Context, name, containerPath, hostPath string) error

	// Logs returns the container's accumulated stdout/stderr. If follow is true,
	// the reader streams new output until ctx is canceled.
	Logs(ctx context.Context, name string, follow bool) (io.ReadCloser, error)
}
