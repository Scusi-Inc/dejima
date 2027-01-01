package api

import (
	"time"

	"github.com/aoos/dejima/internal/githubid"
	"github.com/aoos/dejima/internal/ledger"
	"github.com/aoos/dejima/internal/providercreds"
)

// IslandInfo is the public view of an island returned by the API.
type IslandInfo struct {
	Name string `json:"name"`
	// Title is the cosmetic display name; empty means show Name. Name remains the
	// durable handle the CLI addresses by.
	Title string `json:"title,omitempty"`
	Repo  string `json:"repo"`
	// Agent is the island's agent type (e.g. "claude-code", "codex", "headless").
	Agent string `json:"agent"`
	Image string `json:"image"`
	// Cmd is the user-supplied entrypoint for headless islands; empty for
	// the built-in CLI agents.
	Cmd string `json:"cmd,omitempty"`
	// NoRepo marks an island created with a deliberately empty /workspace and no
	// origin. Callers need this to tell "empty on purpose" from "the clone
	// failed" — the two look identical from outside, and the whole reason
	// no_repo is an explicit opt-in is that they must not be confused. It also
	// changes what deleting the island costs: with no remote, nothing inside has
	// a copy anywhere else.
	NoRepo bool `json:"no_repo,omitempty"`
	// Role is "" (work island) or "home" (a Home Island hosting an assistant brain).
	Role  string            `json:"role,omitempty"`
	Owner string            `json:"owner,omitempty"`
	Tags  map[string]string `json:"tags,omitempty"`
	// GitHubCredMissing is set when the island NAMES a GitHub identity that no
	// longer resolves for its tenant (deleted, or now out-of-tenant under the
	// owner-scoping rules) — so clone/push will fail. A health surface so the
	// operator/member can re-connect (docs/github-identities.md), not a silent
	// break. Not set for islands that name no identity.
	GitHubCredMissing bool `json:"github_cred_missing,omitempty"`
	// GitHubHostCredential reports whether this island may use the HOST
	// operator's own gh login (account-wide read). Nil on list responses that
	// don't compute it. Grandfathered marks an island still carrying the grant
	// the deny-by-default migration wrote, i.e. one nobody has decided about.
	GitHubHostCredential *HostGitHubCredentialView `json:"github_host_credential,omitempty"`
	// SecretsCount is how many secrets the island has. Read from the per-island
	// metadata only — never the keychain — so listing stays cheap enough for the
	// dashboard's poll. A count, never the names' values.
	SecretsCount int    `json:"secrets_count,omitempty"`
	State        string `json:"state"`     // desired state from config
	Container    string `json:"container"` // observed status from runtime
	// NoHibernate is true when the island is pinned awake (exempt from idle
	// auto-hibernate). Set via PATCH /v1/islands/{name} (dejima pin/unpin).
	NoHibernate bool            `json:"no_hibernate,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	LastUsedAt  time.Time       `json:"last_used_at"`
	Attached    []PresenceEntry `json:"attached,omitempty"`
	Stats       *IslandStats    `json:"stats,omitempty"`
	AgentState  *AgentStateInfo `json:"agent_state,omitempty"`
	Git         *GitInfo        `json:"git,omitempty"`
	Health      *IslandHealth   `json:"health,omitempty"`
	Disk        *IslandDisk     `json:"disk,omitempty"`
	// Resources are the island's configured caps + OOM priority (nil OOMPriority
	// means the smart default applies). Present on both the list and detail
	// endpoints — cheap (read from island config) and needed alongside Stats so a
	// client can compute usage as a "% of cap".
	Resources *Resources `json:"resources,omitempty"`
	// Agents is the island's agents. For islands created before multi-agent
	// support it carries a single synthesized entry mirroring Agent.
	Agents []AgentInfo `json:"agents,omitempty"`
	// GitHubIdentity names which daemon GitHub identity this island clones and
	// pushes as. Empty means the daemon default (or the host's ~/.config/gh when
	// no identities are configured), so an empty value is a real answer and not a
	// missing one.
	//
	// Surfaced because it was not: an operator could see the identity LIST and
	// could not see which island used which, so "what breaks if I remove this
	// credential" had no answer from any client. `dejima github rm` asks this.
	GitHubIdentity string `json:"github_identity,omitempty"`
	// ReapsOrphans reports whether this container has an init as PID 1 to reap
	// processes whose parent exited first. Detail endpoint only.
	//
	// THREE-STATE ON PURPOSE. nil means the runtime couldn't be asked, which is
	// not the same as false and must never render as "fine": a container created
	// before the daemon passed --init leaks a zombie per orphaned process for its
	// whole life, and the daemon's own source says it passes --init, so the
	// record cannot answer this. Only the runtime can.
	ReapsOrphans *bool `json:"reaps_orphans,omitempty"`
	// BuiltVersion / UpgradedVersion are the version-skew stamp: the daemon build
	// the island's container was first created against, and the build of its most
	// recent `dejima upgrade` recreate. A stamp behind the running daemon means the
	// island was built from an older image and may carry stale /opt shims. Both
	// empty for islands created before version stamping (provenance unknown).
	BuiltVersion string `json:"built_version,omitempty"`
	// HomeSnapshots are automatic pre-destruction copies of the home volume.
	// Present so a client can show what a reset can be undone from without a
	// second round trip — the moment someone needs this, they need it fast.
	HomeSnapshots   []HomeSnapshotInfo `json:"home_snapshots,omitempty"`
	UpgradedVersion string             `json:"upgraded_version,omitempty"`
	// ImageStale reports whether this island's CONTAINER is running an image
	// other than the one its tag resolves to now — the direct question the
	// version stamps above only approximate. The stamps track the daemon's
	// version, so `dejima image build` alone moves the image while every stamp
	// stays level; an operator hit exactly that and had no signal anywhere.
	//
	// A POINTER because absent means "could not determine" — an engine that
	// won't answer knows nothing about staleness, and rendering that as
	// "upgrade" would nag about an island that may be current. Detail endpoint
	// only (it costs two engine inspects).
	ImageStale *bool `json:"image_stale,omitempty"`
	// NeverHeardFrom is the zero-heartbeat liveness flag: true when the island's
	// container is running yet NO agent has emitted a single agent-state event
	// since boot, and the island is past a short grace window (so a just-started
	// island isn't falsely flagged). This is the direct broken-shim signal — a
	// stale socket→TCP notify hook silently no-ops, so the heartbeat never fires
	// and mail-nudges / idle-hibernate / the idle metric all go dark with no error.
	NeverHeardFrom bool `json:"never_heard_from,omitempty"`
	// Identity is the operator-set visual identity (color + glyph) for the island.
	// Omitted when unset — the TUI then falls back to its deterministic per-name
	// default (islandIdentity). Set/cleared via PUT /v1/islands/{name}/identity.
	// (Backend populate + the PUT route are d5's; this field is the shared seam.)
	Identity *IslandIdentity `json:"identity,omitempty"`
}

// IslandIdentity is an operator-chosen color + glyph override for an island.
// Color is a hex string (#rgb or #rrggbb); Glyph is exactly one rune.
type IslandIdentity struct {
	Color string `json:"color"`
	Glyph string `json:"glyph"`
}

// ContainmentLevel says whether Dejima GATES an agent or merely watches it.
//
// It exists because those two states are indistinguishable from the outside and
// the difference is the entire product. An agent Dejima observes but does not
// gate has no Port scopes, no MCP grants, no links and no capabilities — not
// because everything is denied, but because nothing is asked. The grants pane
// cannot tell those apart: at total == 0 with credentials confirmed it renders
// "✓ fully contained" in green (tui_grants.go:201). It is not being lied to; it
// is being asked a question it has no way to answer.
//
// THE ZERO VALUE IS "" AND IS NOT A LEVEL. That is the load-bearing decision. If
// the zero value were a valid level, every record that forgot to set it would
// silently CLAIM that level — and the claim that matters is the reassuring one,
// so the failure would always land in the dangerous direction. "" means nobody
// said, it is distinguishable from every real answer, and every reader must
// treat it as NOT CONTAINED. The least reassuring answer is the safe default;
// the most reassuring one never is.
//
// Go cannot make a struct field required, so this is not a compile-time
// guarantee and should not be described as one. What holds it up: a zero that
// names no level, a server that stamps the level at the boundary, readers that
// fail safe, and a test that no path emits "".
type ContainmentLevel string

const (
	// ContainmentContained is an agent inside an island: gated by the Port broker,
	// its crossings ledgered.
	ContainmentContained ContainmentLevel = "contained"
	// ContainmentObserved is an agent Dejima can SEE and cannot STOP. It runs
	// outside any island, reads whatever its user can read, and holds whatever
	// credentials its user holds. Dejima records what it reports about itself;
	// nothing gates it.
	//
	// NAMED "observed", NOT "adopted", and that was a decision rather than a
	// preference. `dejima adopt` already ships and means the OPPOSITE — migrating
	// a local project INTO an island, i.e. maximum containment. One verb for both
	// ends of the only axis this product has would put a false-containment claim
	// in the vocabulary itself, where every future surface is built out of it.
	//
	// The asymmetry is what settles it: guess wrong about `dejima adopt` and you
	// get an island nobody needed. Guess wrong about this one and you believe a
	// loose agent is contained.
	ContainmentObserved ContainmentLevel = "observed"
)

// Contained reports whether this level is a positive containment claim. Anything
// else — including the empty zero value — is not. Written as a method so the
// fail-safe reading is in ONE place: `if a.Containment == ContainmentContained`
// scattered across call sites is how one of them ends up written the other way
// round and defaults an unset record to gated.
func (c ContainmentLevel) Contained() bool { return c == ContainmentContained }

// ObservedAgent is an agent Dejima can SEE and cannot STOP: running outside any
// island, reading whatever its user reads, holding whatever credentials its user
// holds. Dejima records what it reports about itself; nothing gates it.
//
// ITS OWN TYPE, NOT AgentInfo, and that is d2's argument rather than mine — I
// shipped it as a shared type first and they were right. AgentInfo carries Tmux,
// Branch, Worktree and Attachable, which for an observed agent are meaningless
// or actively misleading. Attachable is the sharp one: attaching is something
// Dejima can do to an agent it LAUNCHED and cannot do to one it merely watched,
// and that field drives real affordances in five call sites. A field that does
// not exist cannot be set by a later refactor or read by a hopeful renderer.
//
// My counter-argument was that two types make every list and count grow a second
// path, and the ones that forget it silently show only contained agents. It does
// not hold here: merging the two lists is the exact failure the design forbids,
// so sharing a type to make merging easy optimises for the thing nobody wants.
// Separate types make "these are different kinds of thing" true at the type
// level, which is the same reasoning as the containment field itself, one layer
// up.
type ObservedAgent struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	// Containment is carried ON THE RECORD, deliberately, and is NOT omitempty.
	//
	// A consumer must be able to read containment off the entry rather than infer
	// it from which endpoint the entry arrived on. Inferring re-hides the
	// guarantee one layer up from where the field fixed it: a surface that
	// reasons "this came from the observed list, so it is observed" is one
	// refactor away from being handed a merged list.
	//
	// Not omitempty because a record that failed to get stamped should appear on
	// the wire as "" rather than vanish. An absent field and an unset one both
	// decode to "" and both read as NOT contained, so the ambiguity already
	// resolves safely — but visible is better than absent when the thing you are
	// debugging is a missing stamp. (d2 checked this on AgentInfo and correctly
	// found no bug; recording it here so it is not re-reported.)
	Containment ContainmentLevel `json:"containment"`
	// Alive, LastActive and Working are the read-only state — what the agent
	// reports about ITSELF. Dejima does not verify any of it, which is the whole
	// difference between observing and gating.
	Alive      bool      `json:"alive"`
	LastActive time.Time `json:"last_active,omitempty"`
	Working    string    `json:"working,omitempty"`
	// Source records how this agent was discovered, so an operator can answer
	// "why does Dejima know about this" without guessing.
	Source string `json:"source,omitempty"`
}

// ObservedAgentsResponse is the enumeration seam for observed agents.
//
// A SEPARATE COLLECTION, NOT A FLAG ON THE ISLAND LIST. An observed agent has no
// island, so it cannot appear in IslandInfo.Agents — there is nothing to nest it
// under. The consequence is the useful part: every island-keyed surface is
// UNREACHABLE from an observed agent by construction, not by anyone remembering
// a rule.
//
// The grants pane is the case that matters. It takes an island name and renders
// "✓ fully contained" when nothing is granted — which an observed agent
// satisfies by construction, having no grants because nothing gates it. Because
// observed agents are never enumerated under an island, that pane has no call
// site to reach them from.
type ObservedAgentsResponse struct {
	// Agents are the observed agents, each stamped ContainmentObserved by the
	// server. Never contained: this collection is the source of that fact, the
	// same way an island's agent list is the source of the contained one.
	Agents []ObservedAgent `json:"agents"`
	// Registered reports whether any mechanism for registering an observed agent
	// exists yet. FALSE TODAY, and stated rather than left to be inferred from an
	// empty list: "none registered" and "registration is not built" are different
	// answers, and a client that renders an empty section for the second one is
	// claiming Dejima looked and found nothing.
	Registered bool `json:"registered"`
}

// AgentInfo is the public view of one agent within an island.
type AgentInfo struct {
	ID string `json:"id"`
	// Containment is stamped by the SERVER at the boundary, from the source of
	// truth — never carried up from a stored record. An agent enumerated as part
	// of an island is contained BECAUSE it is in an island; that is what toInfo
	// knows and the record does not.
	//
	// Both a field and a location encode containment, so they can disagree.
	// Stamping at the boundary is what stops them: the field restates what the
	// collection already implies, for clients that merge the two lists, rather
	// than making an independent claim that can drift from where the agent
	// actually lives.
	Containment ContainmentLevel `json:"containment,omitempty"`
	Type        string           `json:"type"`
	Label       string           `json:"label,omitempty"`
	Tmux        string           `json:"tmux,omitempty"`
	Branch      string           `json:"branch,omitempty"`
	Worktree    string           `json:"worktree,omitempty"`
	Attachable  bool             `json:"attachable"`
	// CreatedAt is when the agent was added to the island — the basis for its
	// displayed uptime/age. Zero for legacy agents persisted before this field.
	CreatedAt time.Time `json:"created_at,omitempty"`
	// State is the agent's session liveness: "running", "stopped" (no tmux
	// session), "exited" (session alive but the agent process died and only a
	// shell prompt remains), or "" (not probed). Detail endpoint only.
	State      string          `json:"state,omitempty"`
	AgentState *AgentStateInfo `json:"agent_state,omitempty"`
	Attached   []PresenceEntry `json:"attached,omitempty"`
	// Restarts is how many times a supervised (Restart) headless agent has
	// crashed and been respawned by its supervisor loop — counted from the
	// per-agent log. A climbing count is how a crash-loop (e.g. OOM) shows up,
	// since a supervised agent's session stays "running". Detail endpoint only.
	Restarts int `json:"restarts,omitempty"`
	// Error is the last orchestration failure for this agent — e.g. its worktree
	// or tmux session couldn't be created. Empty when the agent came up cleanly.
	Error   string    `json:"error,omitempty"`
	ErrorAt time.Time `json:"error_at,omitempty"`
	// Provider/Model echo the agent's configured LLM target (only meaningful for
	// frameworks that reach a model over a provider API key; empty otherwise).
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// ProviderKeySet reports whether the daemon has a provider credential to
	// inject for this agent's provider.
	ProviderKeySet bool `json:"provider_key_set,omitempty"`
	// AuthState is the proactive LLM-credential readiness, computed from the
	// handler registry + provider store (never from logs): "missing-provider-auth"
	// when a key-requiring agent has no resolvable key (it will fail at first
	// task), else "" (ready, or the agent needs no provider key).
	AuthState string `json:"auth_state,omitempty"`
	// Usage is the agent's adapter-REPORTED token/cost (Claude Code today).
	// OMITTED entirely for adapters that don't report — clients render "n/a"
	// rather than a fake zero. Detail endpoint only.
	Usage *AgentUsage `json:"usage,omitempty"`
	// Ephemeral / SpawnedBy surface an agent-spawned sub-agent and its lineage
	// (the spawning agent's id). Empty/false for operator-created agents.
	// SpawnedByLabel is the spawner's human name, so lineage renders as a name.
	Ephemeral      bool   `json:"ephemeral,omitempty"`
	SpawnedBy      string `json:"spawned_by,omitempty"`
	SpawnedByLabel string `json:"spawned_by_label,omitempty"`
}

// RefID / RefLabel let an AgentInfo satisfy project.AgentRef, so the CLI can
// resolve a user-supplied agent ref (id or label) against the island's agent
// list with the same shared resolver the daemon uses.
func (a AgentInfo) RefID() string    { return a.ID }
func (a AgentInfo) RefLabel() string { return a.Label }

// AgentUsage is an agent's self-reported token/cost for its session, ingested
// from the agent's own usage hook over the in-island token path. Dejima can't
// observe the (opaque, outbound) LLM call, so these numbers come FROM the agent;
// an adapter that doesn't report leaves AgentInfo.Usage nil → "n/a" (we never
// fake uniform coverage). InputTokens aggregates fresh + cached input so
// InputTokens + OutputTokens == TotalTokens. CostUSD is nil when the model
// isn't in the price table (tokens still show; cost renders n/a).
type AgentUsage struct {
	InputTokens  int       `json:"input_tokens"`
	OutputTokens int       `json:"output_tokens"`
	TotalTokens  int       `json:"total_tokens"`
	CostUSD      *float64  `json:"cost_usd,omitempty"`
	Source       string    `json:"source"` // reporting adapter, e.g. "claude-code"
	AsOf         time.Time `json:"as_of"`
	// Model is the id that ACTUALLY served the agent's most recent turn, as the
	// adapter read it back off its own transcript (e.g. "claude-opus-5"). It
	// arrived with every usage report from the start — cost is derived from it —
	// and was dropped here rather than carried, so nothing could show it.
	//
	// NOT the same fact as AgentInfo.Model, and the two must not be merged.
	// AgentInfo.Model is the target Dejima CONFIGURED for a provider-key
	// framework; this is what an agent REPORTS having used. For Claude Code the
	// configured field is empty (it picks its own model), and the two can also
	// simply disagree — an operator's in-session `/model` changes what runs
	// without touching what was configured. An intent and an observation that
	// share a name get read as one fact by whoever arrives later.
	Model string `json:"model,omitempty"`
}

// HomeSnapshotInfo is one automatic copy of an island's home volume, taken
// before something destroyed it.
type HomeSnapshotInfo struct {
	Volume  string    `json:"volume"`
	TakenAt time.Time `json:"taken_at"`
	Reason  string    `json:"reason"`
}

// IslandHealth surfaces crash-relevant facts that a remote client can't observe
// itself (they require container-engine access). Populated on the detail
// endpoint only. RestartCount > 0 or OOMKilled signal an unhealthy island.
type IslandHealth struct {
	OOMKilled    bool `json:"oom_killed"`
	RestartCount int  `json:"restart_count"`
	ExitCode     int  `json:"exit_code,omitempty"`
}

// IslandStats is a snapshot of the container's resource usage.
type IslandStats struct {
	MemoryUsageBytes uint64  `json:"memory_usage_bytes"`
	MemoryLimitBytes uint64  `json:"memory_limit_bytes"`
	CPUPercent       float64 `json:"cpu_percent"`
}

// AgentStateInfo is the most recent operational signal from the agent itself,
// derived from agent-event hooks (currently emitted by the Claude Code shim).
// Latest may be empty if the agent hasn't emitted any events.
type AgentStateInfo struct {
	Latest    string    `json:"latest"` // e.g. "waiting-for-input", "task-complete", "error"
	UpdatedAt time.Time `json:"updated_at"`
}

// GitInfo summarizes the workspace's git state. Only populated on the detail
// endpoint (GET /v1/islands/:name) and only for running islands. Computed
// lazily via container exec and cached briefly to avoid spamming the island.
type GitInfo struct {
	Branch     string `json:"branch"`
	Clean      bool   `json:"clean"`
	Ahead      int    `json:"ahead"`
	Behind     int    `json:"behind"`
	DirtyFiles int    `json:"dirty_files"`
}

// OverviewResponse is the body of GET /v1/overview — server-wide totals
// plus substrate health (Docker reachable, island image present).
type OverviewResponse struct {
	TotalIslands       int       `json:"total_islands"`
	Running            int       `json:"running"`
	Hibernated         int       `json:"hibernated"`
	Errored            int       `json:"errored"`
	AttachedClients    int       `json:"attached_clients"`
	MemoryUsageBytes   uint64    `json:"memory_usage_bytes"`
	MemoryLimitBytes   uint64    `json:"memory_limit_bytes"`
	CPUPercent         float64   `json:"cpu_percent"`
	DaemonStartedAt    time.Time `json:"daemon_started_at"`
	WebhookCount       int       `json:"webhook_count"`
	DockerReachable    bool      `json:"docker_reachable"`
	IslandImagePresent bool      `json:"island_image_present"`
	IslandImage        string    `json:"island_image,omitempty"`
	// HostTerminalsEnabled lets a client (the TUI) show the Host section only
	// when the daemon was started with --host-terminals.
	HostTerminalsEnabled bool `json:"host_terminals_enabled"`
	// SSHAddr is the SSH-façade listen addr, empty unless dejimad was started
	// with --ssh. Lets clients (the TUI, `dejima ssh config/info`) show the
	// connection target and generate an ssh config entry. The bind host may be
	// wildcard/empty (":2222"); clients resolve a reachable host themselves.
	SSHAddr string `json:"ssh_addr,omitempty"`
	// SSHHostKey is the façade's host public key (OpenSSH "ssh-ed25519 AAAA…"
	// line), served with SSHAddr so a client pins it in a known_hosts file it
	// manages — so `dejima agent open`'s tunnel verifies the key over the trusted
	// API rather than TOFU, and a rotated key self-heals instead of failing with
	// "REMOTE HOST IDENTIFICATION HAS CHANGED". Empty on daemons predating this.
	SSHHostKey string `json:"ssh_host_key,omitempty"`
	// DaemonVersion / APIVersion let a client detect skew against the daemon.
	// APIVersion is 0 from daemons predating version reporting.
	DaemonVersion string `json:"daemon_version,omitempty"`
	APIVersion    int    `json:"api_version,omitempty"`
	// Panicked is true while the ~/.dejima/PANIC flag is set: every island is
	// stopped and the daemon won't auto-start them until panic is cleared.
	Panicked bool `json:"panicked,omitempty"`
	// Substrate memory: HostMemoryBytes is the daemon host's physical RAM;
	// VMMemoryBytes is the container runtime's memory ceiling (the colima/Docker
	// Desktop VM total on macOS — the pool ALL islands share); VMRecommendedBytes
	// is the size dejima suggests for this host. When the VM is far below the
	// recommendation the TUI raises a substrate banner — a too-small VM is the
	// root cause of island OOMs (#23). All 0 when undeterminable.
	HostMemoryBytes    uint64 `json:"host_memory_bytes,omitempty"`
	VMMemoryBytes      uint64 `json:"vm_memory_bytes,omitempty"`
	VMRecommendedBytes uint64 `json:"vm_recommended_bytes,omitempty"`
	// Substrate storage, the same host-wide shape as the memory figures above.
	// DiskUsedBytes is what Dejima's island volumes occupy; DiskCapacityBytes /
	// DiskFreeBytes describe the filesystem those volumes live on — on macOS the
	// colima/Docker Desktop VM disk, which is the pool all islands share and is
	// NOT the Mac's SSD.
	//
	// Free space is measured with one `df` inside a running island, so a host
	// with nothing running reports used-only. 0 means UNDETERMINABLE and must
	// not be rendered as "no space left".
	DiskUsedBytes     int64 `json:"disk_used_bytes,omitempty"`
	DiskCapacityBytes int64 `json:"disk_capacity_bytes,omitempty"`
	DiskFreeBytes     int64 `json:"disk_free_bytes,omitempty"`
	// Owner / Role identify the AUTHENTICATED caller (multi-tenant "who am I"), so
	// a client can drive the own-vs-all lens: the host owner (role "owner") sees
	// all islands and can filter to Owner; a teammate is already server-filtered.
	// Empty on callers without a resolved identity.
	Owner string `json:"owner,omitempty"`
	Role  string `json:"role,omitempty"`
}

// AggregateResponse is the privacy-preserving host-wide rollup returned by GET
// /v1/aggregate (multi-tenant design, capRead + any authenticated caller). It
// carries counts + totals across ALL islands and NEVER any names, repos, owners,
// or per-island rows — so a teammate can see shared-host utilization without
// seeing what's running. Field tags are the locked contract between the client
// (this type, a2) and the server handler (a1's P3). Memory fields are uint64 to
// match OverviewResponse; disk is int64 to match disk.total_bytes.
// HealthzResponse is the reachability probe's body. Version is the DAEMON's
// version — deliberately not the caller's, which is the confusion this field
// exists to end: a client (or an agent's island-baked CLI) knows its own build
// stamp and previously had no way to learn the daemon's.
type HealthzResponse struct {
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
}

type AggregateResponse struct {
	TotalIslands     int     `json:"total_islands"`
	Running          int     `json:"running"`
	Hibernated       int     `json:"hibernated"`
	MemoryUsageBytes uint64  `json:"memory_usage_bytes"`
	MemoryLimitBytes uint64  `json:"memory_limit_bytes"`
	CPUPercent       float64 `json:"cpu_percent"`
	DiskTotalBytes   int64   `json:"disk_total_bytes"`
	// Capacity and free space of the filesystem the island volumes share. 0 =
	// undeterminable (nothing running to measure through); see OverviewResponse.
	DiskCapacityBytes int64 `json:"disk_capacity_bytes,omitempty"`
	DiskFreeBytes     int64 `json:"disk_free_bytes,omitempty"`
}

// AdminUpdateRequest is the body of POST /v1/admin/update. Execute=false (the
// default) reports the plan without changing anything.
type AdminUpdateRequest struct {
	Execute bool `json:"execute"`
	// Force applies the update even while terminal sessions are attached. The
	// daemon restart drops every attached client, so by default an Execute with
	// clients attached is deferred (Deferred=true) instead of yanking them.
	Force bool `json:"force,omitempty"`
}

// AdminUpdateResponse reports the daemon's update status and, when Execute was
// set and an update is available, that the apply has started (the daemon then
// restarts, so this response is the client's confirmation it began).
type AdminUpdateResponse struct {
	Current         string `json:"current"`
	Latest          string `json:"latest"`
	Mode            string `json:"mode"` // source | release
	UpdateAvailable bool   `json:"update_available"`
	Applying        bool   `json:"applying"`
	// Deferred is set when an available update was NOT applied because terminal
	// sessions are attached and Force was not set; AttachedClients is how many.
	// The caller retries with Force (or once the terminals detach) to apply.
	Deferred        bool `json:"deferred,omitempty"`
	AttachedClients int  `json:"attached_clients,omitempty"`
}

// AuthorizeSSHKeyRequest authorizes a public key fleet-wide via the operator
// API, so any operator device can enroll its own key without copying it to the
// daemon host (and the daemon — which owns the file — performs the write).
type AuthorizeSSHKeyRequest struct {
	PublicKey string `json:"public_key"` // an OpenSSH "ssh-… AAAA… [comment]" line
}

// AuthorizeSSHKeyResponse returns the enrolled key's fingerprint.
type AuthorizeSSHKeyResponse struct {
	Fingerprint string `json:"fingerprint"`
}

// SSHKeyInfo is one authorized key, for listing.
type SSHKeyInfo struct {
	Fingerprint string `json:"fingerprint"`
	Type        string `json:"type"`
	Comment     string `json:"comment"`
}

// ListSSHKeysResponse is the set of fleet-wide authorized keys.
type ListSSHKeysResponse struct {
	Keys []SSHKeyInfo `json:"keys"`
}

// CreateIslandRequest is the body of POST /v1/islands.
type CreateIslandRequest struct {
	Name      string    `json:"name,omitempty"`  // optional; derived from repo if empty
	Repo      string    `json:"repo"`            // required
	Agent     string    `json:"agent,omitempty"` // defaults to "claude-code"
	Image     string    `json:"image,omitempty"` // defaults to "dejima/island:latest"
	Resources Resources `json:"resources,omitempty"`
	// SeedPath, when set, is a host path bind-mounted read-only as the clone
	// source (see reposrc local-copy mode). Only valid against a local daemon;
	// Repo then holds the upstream URL to set as origin, or "" for no remote.
	SeedPath string `json:"seed_path,omitempty"`
	// NoRepo creates an island with no checkout at all: an empty /workspace and
	// no origin. For the things that genuinely have no repo — assistant brains
	// (OpenClaw, Letta, Hermes, Goose), headless task runners, scratch sandboxes,
	// evaluating a tool before it's a project — rather than making the operator
	// invent an empty repo to satisfy a check.
	//
	// It is an EXPLICIT opt-in, never inferred from an empty Repo. A repo URL
	// eaten by the shell, or a variable that expanded to nothing, must fail
	// loudly rather than silently produce an empty island that looks exactly
	// like a clone that didn't happen. Name is required in this mode — there is
	// no repo to derive one from.
	NoRepo bool `json:"no_repo,omitempty"`
	// FromDir seeds /workspace from a host DIRECTORY that is not a git repo —
	// the most common thing a person actually has: scratch analysis, a folder of
	// documents, a project started before anyone ran `git init`.
	//
	// A thin wrapper over the brokered recursive intake, NOT a second way to move
	// host files in: the daemon grants a Port scope for the directory, runs the
	// same per-file ledgered crossing, then drops the scope. The grant IS the
	// audit trail for how those files got there. A create-time copy that bypassed
	// Port would reintroduce the unaudited door folder import exists to close.
	//
	// A folder-sourced island is repo-less but NOT empty, which is why it sets
	// NoRepo without the caller passing no_repo.
	FromDir string `json:"from_dir,omitempty"`
	// KeepScope leaves the Port scope granted after seeding. Off by default: the
	// grant is needed to COPY, not to keep, and a scope nobody asked to retain is
	// standing host-file access the operator never decided to give.
	KeepScope bool `json:"keep_scope,omitempty"`
	// GitInit runs `git init` in the seeded workspace. EXPLICIT, never implied.
	// A fabricated repo makes the agent commit into something nobody can push,
	// hands purge's unpushed-work guard a remote-less repo to have opinions about,
	// and makes `agent rm`'s `git status` reasoning meaningless. Defaulting it on
	// creates a state whose surface implies something untrue.
	GitInit bool `json:"git_init,omitempty"`
	// Cmd is the entrypoint command for agent="headless" islands (e.g.
	// "python my_loop.py"). Required when Agent is "headless"; ignored
	// otherwise. The container runs the command via /bin/sh -c, so shell
	// quoting applies.
	Cmd string `json:"cmd,omitempty"`
	// Agents, when non-empty, seeds the island with multiple agents: element 0
	// is the primary, the rest are added as co-located agents at provision time.
	// When empty, the scalar Agent/Cmd above describe a single agent (back-compat).
	Agents []AgentSpecRequest `json:"agents,omitempty"`
	// Role is the island's purpose: "" (work island, default) or "home" (a Home
	// Island hosting an assistant brain). A home island must be headless (+cmd).
	Role string `json:"role,omitempty"`
	// GitHubIdentity names which daemon GitHub identity this island clones and
	// pushes as (see GET /v1/credentials/github). Empty uses the daemon default,
	// or the host's ~/.config/gh when no identities are configured.
	GitHubIdentity string `json:"github_identity,omitempty"`
	// Owner is a free-form creator label (e.g. "alice@laptop") and Tags are
	// free-form key=value labels (team=web, …); both are informational metadata
	// surfaced in IslandInfo for wrapper dashboards. Optional.
	Owner string            `json:"owner,omitempty"`
	Tags  map[string]string `json:"tags,omitempty"`
	// AllowNoIdentity overrides the doomed-private-clone gate: normally a remote
	// repo that isn't anonymously cloneable and has no GitHub identity is rejected
	// at create (it would come up as an empty, repo-less island). Set true (CLI
	// `--force`) to create anyway and authenticate later.
	AllowNoIdentity bool `json:"allow_no_identity,omitempty"`
}

// CreateIslandResponse is the result of POST /v1/islands: an IslandInfo
// (JSON-flattened via embedding) plus, only on a token-authenticated create by
// a Home Island, the new island's bearer Token. This is the parent-child spawn
// model — the parent brain receives the child's token and drives it over the
// same autonomy path, so there is no god-token. Operator-driven creates (unix
// socket / tailnet) leave Token empty, making the JSON byte-identical to a bare
// IslandInfo for existing clients.
type CreateIslandResponse struct {
	IslandInfo
	Token string `json:"token,omitempty"`
}

// UpdateIslandRequest is the body of PATCH /v1/islands/{name}. Only cosmetic,
// in-place-editable fields live here (Name and infra identity are immutable).
// Fields are pointers so a request applies ONLY what it sends — a no_hibernate
// update doesn't clobber the title, and vice-versa.
type UpdateIslandRequest struct {
	Title *string `json:"title,omitempty"`
	// NoHibernate pins the island awake (exempt from idle auto-hibernate). nil
	// leaves the current setting unchanged.
	NoHibernate *bool `json:"no_hibernate,omitempty"`
}

// CreateScheduleRequest is the body of POST /v1/islands/{name}/schedules. Exactly
// one of Every (recurring Go duration, e.g. "720h") or At (one-shot RFC3339 time)
// is required. Task is an optional prompt injected into Agent (id/label; ""=the
// primary) once the island wakes.
type CreateScheduleRequest struct {
	Every string `json:"every,omitempty"`
	At    string `json:"at,omitempty"`
	Task  string `json:"task,omitempty"`
	Agent string `json:"agent,omitempty"`
}

// ScheduleInfo is the public view of a wake schedule.
type ScheduleInfo struct {
	ID        string    `json:"id"`
	Every     string    `json:"every,omitempty"`
	Task      string    `json:"task,omitempty"`
	Agent     string    `json:"agent,omitempty"`
	NextDue   time.Time `json:"next_due"`
	LastRun   time.Time `json:"last_run,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// AgentSpecRequest describes one agent to create — either as an element of
// CreateIslandRequest.Agents or the body of POST /v1/islands/{name}/agents.
type AgentSpecRequest struct {
	Type  string `json:"type,omitempty"`  // defaults to the island/default agent
	Label string `json:"label,omitempty"` // optional, renamable
	Cmd   string `json:"cmd,omitempty"`   // required only for headless
	// Provider/Model select the LLM target for key-requiring frameworks. Provider
	// names a daemon credential (see /v1/credentials/providers); Model is the
	// "provider/model" string. Both optional; only meaningful when the agent type
	// RequiresProviderKey.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// Ephemeral requests an auto-reaped sub-agent. An in-island token (an
	// agent-initiated spawn) MUST set this — a token may only create ephemeral
	// sub-agents within the operator's spawn grant, never persistent agents.
	// SpawnedBy is the spawning agent's id (lineage / depth-cap input).
	Ephemeral bool   `json:"ephemeral,omitempty"`
	SpawnedBy string `json:"spawned_by,omitempty"`
}

// Resources mirrors project.Resources for API transport.
type Resources struct {
	Memory string `json:"memory,omitempty"`
	CPUs   string `json:"cpus,omitempty"`
	Disk   string `json:"disk,omitempty"`
	// OOMPriority stack-ranks islands for the OOM killer: higher = more protected
	// (killed later). nil = unset → smart default at create (headless brains start
	// expendable). Maps to docker --oom-score-adj (inverted) in the daemon.
	OOMPriority *int `json:"oom_priority,omitempty"`
}

// UpdateResourcesRequest is the body of PUT /v1/islands/:name/resources. Pointer
// fields distinguish "leave unchanged" (nil) from an explicit value (incl. ""
// for Memory → unlimited).
type UpdateResourcesRequest struct {
	Memory *string `json:"memory,omitempty"`
	// CPUs caps how much processor an island may take, in cores ("2", "0.5").
	// "" removes the cap.
	//
	// It was settable only at create (`dejima new --cpus`) and defaulted to
	// unlimited, so an island that already existed could take the whole host.
	// A seven-agent island reached 410% — four cores — and took the Docker VM
	// down with it, and there was no supported way to bound it afterwards.
	//
	// A cap does not stop agents working. It bounds how much of the host they
	// take while they do: seven agents under a four-core cap all still run,
	// sharing four cores instead of saturating the box.
	CPUs        *string `json:"cpus,omitempty"`
	OOMPriority *int    `json:"oom_priority,omitempty"`
}

// UpdateResourcesResponse echoes the stored resources and flags whether a change
// needs a container recreate to take effect (true when OOMPriority changed —
// --oom-score-adj is set at create only; Memory applies live via docker update).
type UpdateResourcesResponse struct {
	Resources       Resources `json:"resources"`
	RestartRequired bool      `json:"restart_required"`
}

// ExecRequest is the body of POST /v1/islands/:name/exec.
type ExecRequest struct {
	Cmd []string `json:"cmd"`
}

// ExecResponse is returned by POST /v1/islands/:name/exec.
type ExecResponse struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// IslandDisk reports an island's on-disk volume usage (detail endpoint only;
// from `docker system df -v`, cached). Bytes are 0 when the storage driver
// doesn't report size. WorkspaceBytes is the code volume, HomeBytes the
// per-island home (creds + agent state); Total is their sum.
type IslandDisk struct {
	WorkspaceBytes int64 `json:"workspace_bytes"`
	HomeBytes      int64 `json:"home_bytes"`
	TotalBytes     int64 `json:"total_bytes"`
}

// CloneIslandRequest is the body of POST /v1/islands/{name}/clone.
type CloneIslandRequest struct {
	NewName string `json:"new_name"`
}

// PanicRequest is the optional body of POST /v1/panic.
type PanicRequest struct {
	Reason string `json:"reason,omitempty"`
}

// PanicResponse is returned by the /v1/panic endpoints. Affected is the number
// of islands stopped (on engage) or restarted (on clear).
type PanicResponse struct {
	Panicked bool   `json:"panicked"`
	Affected int    `json:"affected"`
	Reason   string `json:"reason,omitempty"`
}

// PushCredentialsRequest is the body of PUT /v1/credentials/claude.
// CredentialsJSON is the verbatim content of a Claude Code credentials file
// (the {"claudeAiOauth": ...} blob).
type PushCredentialsRequest struct {
	CredentialsJSON string `json:"credentials_json"`
}

// ClaudeCredentialsStatus is the body of GET /v1/credentials/claude.
// It never carries the secret itself.
type ClaudeCredentialsStatus struct {
	// SeedPresent reports whether a materialized seed file exists, i.e.
	// whether new islands will start with Claude credentials.
	SeedPresent   bool      `json:"seed_present"`
	SeedUpdatedAt time.Time `json:"seed_updated_at,omitempty"`
	// HostSource is where the daemon host can read credentials right now:
	// "keychain", "file", or "" when the host has no Claude login (the seed
	// then only refreshes via `dejima auth push`).
	HostSource string `json:"host_source,omitempty"`
}

// UpdateAgentRequest is the body of POST /v1/islands/:name/agents/:id/update.
type UpdateAgentRequest struct {
	// Resume continues the previous conversation on the relaunch, where the
	// framework supports it.
	Resume bool `json:"resume,omitempty"`
}

// UpdateAgentResponse reports what ran and whether the agent came back on the
// new version. Restarted is false when the update SUCCEEDED and the relaunch did
// not — a state worth naming, because the new version is on disk and the old one
// is still the process.
type UpdateAgentResponse struct {
	Agent     string `json:"agent"`
	Command   string `json:"command"`
	Output    string `json:"output,omitempty"`
	Restarted bool   `json:"restarted"`
}

// GitHubIdentitiesResponse is the body of GET /v1/credentials/github: the
// daemon's GitHub identities without their tokens.
type GitHubIdentitiesResponse struct {
	Identities []GitHubIdentityView `json:"identities"`
	// Dangling lists islands pinned to an identity the store does not have. Kept
	// OUT of Identities because there is no identity to hang them on — that is
	// the whole problem with those islands.
	Dangling []DanglingIdentityPin `json:"dangling,omitempty"`
}

// GitHubIdentityView is an identity plus the islands that resolve to it. The
// embedded Meta flattens in JSON, so a client reading identities[].name is
// unaffected by the added field.
type GitHubIdentityView struct {
	githubid.Meta
	// Islands are the islands whose credential the daemon materializes from this
	// identity — including those that reach it by being the DEFAULT rather than
	// naming it. Empty means nothing uses it, which for a default identity is the
	// signal that refreshing it will change nothing.
	Islands []string `json:"islands"`
}

// DanglingIdentityPin is an island naming a GitHub identity that does not exist.
// It materializes no credential at all, which from inside the island is
// indistinguishable from an expired token and has a different fix.
type DanglingIdentityPin struct {
	Island   string `json:"island"`
	Identity string `json:"identity"`
}

// SetIslandGitHubIdentityRequest is the body of
// PUT /v1/islands/:name/github-identity — repointing which stored identity an
// island clones and pushes as. An empty Identity means "follow the default".
type SetIslandGitHubIdentityRequest struct {
	Identity string `json:"identity"`
}

// SetIslandGitHubIdentityResponse reports the pin that was written and the
// identity it now RESOLVES to. Those differ whenever the pin is empty, and
// reporting only the pin would hide which credential the island actually got.
type SetIslandGitHubIdentityResponse struct {
	Island   string `json:"island"`
	Identity string `json:"identity"`
	Resolved string `json:"resolved"`
	Login    string `json:"login"`
}

// WorkspaceReadyResponse reports whether an island's repo clone has landed in
// /workspace yet (GET /v1/islands/:name/workspace-ready). `dejima connect` polls
// it to avoid attaching into a still-provisioning, empty workspace.
type WorkspaceReadyResponse struct {
	Ready bool `json:"ready"`
	// CloneFailed is set when the island entrypoint RECORDED a failed repo clone
	// (report_clone_failure in image/start.sh writes /home/dejima/.dejima/
	// clone-status). Only meaningful when Ready is false — its presence
	// distinguishes "clone failed" from "still cloning".
	CloneFailed bool `json:"clone_failed,omitempty"`
	// CloneReason is that classifier's value: "auth" | "not-found" | "error".
	// This set is a CONTRACT with report_clone_failure (writer) and the client's
	// cloneFailureHint map (reader) — keep the three in sync; an unknown value
	// still degrades to a generic hint client-side.
	CloneReason string `json:"clone_reason,omitempty"`
}

// PutGitHubIdentityRequest is the body of PUT /v1/credentials/github/:name —
// how a client (e.g. `dejima auth push --github`) seeds or updates an identity.
type PutGitHubIdentityRequest struct {
	Login   string `json:"login"`
	ID      int64  `json:"id,omitempty"`   // GitHub numeric user id, for the canonical noreply commit email
	Host    string `json:"host,omitempty"` // defaults to github.com
	Token   string `json:"token"`
	Default bool   `json:"default,omitempty"` // make this the default identity (host owner only)
	Shared  bool   `json:"shared,omitempty"`  // host owner only: mark a host identity usable by every tenant's islands
	// Scopes is what the token may do (X-OAuth-Scopes at verification time).
	// Empty means a fine-grained token, which reports none — not that it has none.
	Scopes string `json:"scopes,omitempty"`
}

// GitHubDeviceStartResponse is the body of POST /v1/credentials/github/device-flow/start.
// The client shows UserCode + VerificationURI and polls with SessionID. The
// device_code that exchanges for the token is held server-side and never returned.
type GitHubDeviceStartResponse struct {
	SessionID       string `json:"session_id"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	Scopes          string `json:"scopes"` // surfaced so the UX can state what's granted
}

// GitHubDevicePollRequest is the body of POST /v1/credentials/github/device-flow/poll.
type GitHubDevicePollRequest struct {
	SessionID string `json:"session_id"`
	Name      string `json:"name"`              // identity name to store the captured token under
	Default   bool   `json:"default,omitempty"` // host owner only
	Shared    bool   `json:"shared,omitempty"`  // host owner only
}

// GitHubDevicePollResponse reports the flow state. State is one of
// authorization_pending | slow_down | expired | access_denied | authorized. On
// authorized, Identity + Login name the stored credential; on pending/slow_down,
// Interval is the seconds to wait before polling again.
type GitHubDevicePollResponse struct {
	State    string `json:"state"`
	Interval int    `json:"interval,omitempty"`
	Identity string `json:"identity,omitempty"`
	Login    string `json:"login,omitempty"`
}

// DeleteGitHubIdentityResponse reports which islands still referenced the
// identity that was just deleted. Those islands keep working until their next
// credential reseed (reset/upgrade), at which point they fall back to the host
// gh or lose push auth — so the caller should warn about them.
type DeleteGitHubIdentityResponse struct {
	AffectedIslands []string `json:"affected_islands,omitempty"`
}

// ProviderCredentialsResponse is the body of GET /v1/credentials/providers: the
// daemon's LLM provider credentials WITHOUT their keys (providercreds.Meta
// carries only a masked hint).
type ProviderCredentialsResponse struct {
	Providers []providercreds.Meta `json:"providers"`
}

// PutProviderCredentialRequest is the body of PUT /v1/credentials/providers/:provider
// — how a client (`dejima provider set`) seeds or updates a provider key. The
// key is write-only; it is never echoed back.
type PutProviderCredentialRequest struct {
	APIKey  string `json:"api_key"`
	BaseURL string `json:"base_url,omitempty"` // optional endpoint override
	EnvVar  string `json:"env_var,omitempty"`  // override the derived env-var name
	Default bool   `json:"default,omitempty"`  // make this the default provider
}

// DeleteProviderCredentialResponse reports which islands still reference the
// provider that was just deleted (their agents will read missing-provider-auth
// until reconfigured or pointed at another provider).
type DeleteProviderCredentialResponse struct {
	AffectedIslands []string `json:"affected_islands,omitempty"`
}

// AgentConfigRequest is the body of PATCH /v1/islands/:name/agents/:id/config.
// Pointer fields distinguish "leave unchanged" (nil) from an explicit value
// (incl. "" to clear).
type AgentConfigRequest struct {
	Provider *string `json:"provider,omitempty"`
	Model    *string `json:"model,omitempty"`
}

// AgentConfigResponse echoes the agent's resulting provider/model and whether
// the change needs a container recreate to take effect (a Model change rides an
// immutable env var; a Provider/key change re-materializes on the next restart).
type AgentConfigResponse struct {
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	RestartRequired bool   `json:"restart_required"`
}

// AgentTypeCapability describes what a built-in agent type supports — drives the
// provider/model picker and the channels affordance in clients.
type AgentTypeCapability struct {
	Type                string   `json:"type"`
	Interactive         bool     `json:"interactive"`
	RequiresProviderKey bool     `json:"requires_provider_key"`
	SupportedProviders  []string `json:"supported_providers,omitempty"`
	SuggestedModels     []string `json:"suggested_models,omitempty"`
	GatewayPort         int      `json:"gateway_port,omitempty"` // 0 = no localhost UI to open
	// DashboardTokenCmd, run in the container, prints the framework's gateway auth
	// token; `dejima agent open` appends DashboardTokenSuffix (with "{token}"
	// substituted) to the console URL so the browser auto-authenticates. E.g. suffix
	// "#token={token}" (OpenClaw reads the token from the URL fragment). Both empty =
	// open the gateway root.
	DashboardTokenCmd    string `json:"dashboard_token_cmd,omitempty"`
	DashboardTokenSuffix string `json:"dashboard_token_suffix,omitempty"`
	// Bundled marks a tier-1 agent preinstalled in the image; tier-2 agents
	// (Bundled=false) self-install on first launch. InstallCmd is the informational
	// install command a picker can surface as "installs on first use".
	Bundled    bool     `json:"bundled,omitempty"`
	InstallCmd []string `json:"install_cmd,omitempty"`
}

// AgentTypesResponse is the body of GET /v1/agent-types.
type AgentTypesResponse struct {
	Types []AgentTypeCapability `json:"types"`
}

// GitHubReposResponse is the body of GET /v1/credentials/github/:name/repos.
// Capped is true when the identity can see more repos than the single page
// returned, so the browser can say "showing the first N".
type GitHubReposResponse struct {
	Repos  []githubid.Repo `json:"repos"`
	Capped bool            `json:"capped,omitempty"`
}

// CreateGitHubRepoRequest is the body of POST /v1/credentials/github/:name/repos.
//
// Private has no omitempty and is not a pointer, which is a deliberate pair of
// choices. The zero value of this request creates a PUBLIC repository, so the
// field must always be on the wire: a client that forgets it, or a proxy that
// strips empty fields, would otherwise publish a repo the operator asked to keep
// private, and nothing in the response would look wrong.
type CreateGitHubRepoRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Private     bool   `json:"private"`
}

// CreateGitHubRepoResponse carries the repository GitHub actually created —
// its answer, not an echo of the request. An org policy can force visibility and
// GitHub can normalize a name, so the caller must read what came back rather
// than assume it got what it asked for.
type CreateGitHubRepoResponse struct {
	Repo githubid.Repo `json:"repo"`
}

// PortScopeRequest is the body of POST /v1/islands/:name/port/scopes.
type PortScopeRequest struct {
	HostPath string `json:"host_path"`
	Mode     string `json:"mode"` // "ro" (V1); "rw" is rejected until the read-write milestone
}

// PortScopeView is one brokered host-file grant as returned by the API.
type PortScopeView struct {
	Name      string    `json:"name"`
	HostPath  string    `json:"host_path"`
	Mode      string    `json:"mode"`
	GrantedAt time.Time `json:"granted_at"`
}

// PortScopesResponse is the body of GET /v1/islands/:name/port/scopes.
type PortScopesResponse struct {
	Scopes []PortScopeView `json:"scopes"`
}

// CapabilityGrantRequest is the body of POST /v1/islands/:name/capability/grants
// — grant the island permission to invoke a named host capability target.
type CapabilityGrantRequest struct {
	Target string `json:"target"`
}

// CapabilityGrantView is one capability grant as returned by the API.
type CapabilityGrantView struct {
	Target    string    `json:"target"`
	GrantedAt time.Time `json:"granted_at"`
}

// CapabilityGrantsResponse is the body of GET /v1/islands/:name/capability/grants.
type CapabilityGrantsResponse struct {
	Grants []CapabilityGrantView `json:"grants"`
}

// CapabilityExecuteRequest is the body of POST /v1/capabilities/execute. Island
// is supplied by an operator caller; a token-authenticated in-island caller is
// pinned to its own island by its bearer token and Island is ignored.
type CapabilityExecuteRequest struct {
	Island string            `json:"island,omitempty"`
	Target string            `json:"target"`
	Args   map[string]string `json:"args,omitempty"`
}

// CapabilityExecuteResponse is the result of a capability invocation.
type CapabilityExecuteResponse struct {
	OK        bool   `json:"ok"`
	Output    string `json:"output,omitempty"`
	ExitCode  int    `json:"exit_code"`
	LedgerSeq uint64 `json:"ledger_seq,omitempty"`
}

// PortIntakeRequest is the body of POST /v1/islands/:name/port/intake — a
// brokered, read-only copy of a host file (within a granted scope) into the
// island.
type PortIntakeRequest struct {
	Scope  string `json:"scope"`          // scope name to read from
	SrcRel string `json:"src_rel"`        // path relative to the scope's host root
	Dest   string `json:"dest,omitempty"` // container path; default /home/dejima/intake/<scope>/<src_rel>
	// Recursive imports a DIRECTORY, one brokered crossing per file. Opt-in
	// because the blast radius differs by orders of magnitude: the same command
	// that copies one file copies a tree, and "I meant that directory" and "I
	// mistyped a directory" look identical without the flag.
	Recursive bool `json:"recursive,omitempty"`
	// MaxFiles / MaxBytes bound a recursive import and are checked BEFORE the
	// first byte moves. Zero means the server default. The point is that
	// "import my home directory" fails in a second with a number in the message
	// rather than half-copying for ten minutes.
	MaxFiles int   `json:"max_files,omitempty"`
	MaxBytes int64 `json:"max_bytes,omitempty"`
}

// PortIntakeResponse reports a completed intake.
//
// The single-file fields stay populated for a single-file intake, so existing
// callers are unaffected. A recursive intake fills Files/Skipped/Failed and
// reports totals; Src/Dest then name the directory rather than a file.
type PortIntakeResponse struct {
	Scope  string `json:"scope"`
	Src    string `json:"src"`  // resolved host path
	Dest   string `json:"dest"` // container path
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`

	// Recursive results. BatchID groups this import's Ledger entries, which stay
	// one-per-file: --verify walks a hash chain of crossings, and a single batch
	// entry would have no hash for the things that actually crossed.
	Recursive bool               `json:"recursive,omitempty"`
	BatchID   string             `json:"batch_id,omitempty"`
	Files     []PortIntakeFile   `json:"files,omitempty"`
	Skipped   []PortIntakeSkip   `json:"skipped,omitempty"`
	Failed    []PortIntakeFailed `json:"failed,omitempty"`
}

// PortIntakeFile is one file that crossed.
type PortIntakeFile struct {
	Rel    string `json:"rel"` // path relative to the imported directory
	Dest   string `json:"dest"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// PortIntakeSkip is one entry deliberately not imported. Reported rather than
// silently dropped: an import that quietly omits files is its own bug, and the
// caller cannot tell a skipped symlink from a file that was never there.
type PortIntakeSkip struct {
	Rel    string `json:"rel"`
	Reason string `json:"reason"`
}

// PortIntakeFailed is one file that was attempted and did not cross. Files
// listed here did NOT arrive; everything in Files did. There is no rollback —
// un-copying files is a destructive operation invented to tidy up a failure.
type PortIntakeFailed struct {
	Rel   string `json:"rel"`
	Error string `json:"error"`
}

// PortExportRequest is the body of POST /v1/islands/:name/port/export — a
// brokered copy of a file out of the island into the host-owned export staging
// area (~/.dejima/projects/<name>/exports/). It never writes into a user scope;
// writing into a granted scope is the read-write milestone.
type PortExportRequest struct {
	Src string `json:"src"` // container path to export
}

// PortExportResponse reports a completed export to staging.
type PortExportResponse struct {
	Src    string `json:"src"`  // container path
	Dest   string `json:"dest"` // host staging path
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// AuditResponse is the body of GET /v1/audit — the Ledger (brokered-operation
// records plus, when the operational audit log is enabled, api.request and
// lifecycle records), filtered per the request, plus the result of verifying
// the hash chain. Verification always runs over the WHOLE chain regardless of
// any filter or limit: tamper-evidence covers the complete file, not the slice
// the caller asked to see.
type AuditResponse struct {
	Entries  []ledger.Entry `json:"entries"`
	Total    int            `json:"total"`           // entries in the whole ledger (before filtering)
	Returned int            `json:"returned"`        // entries returned after filter + limit
	Verified bool           `json:"verified"`        // whole-chain hash verification result
	Error    string         `json:"error,omitempty"` // chain-verification failure detail
}

// PortWriteRequest is the body of POST /v1/islands/:name/port/write — copy a
// file out of the island INTO a read-write scope on the host.
type PortWriteRequest struct {
	Scope   string `json:"scope"`
	Src     string `json:"src"`      // container path
	DestRel string `json:"dest_rel"` // path within the scope
}

// PortWriteResponse reports a completed write into a scope.
type PortWriteResponse struct {
	Scope  string `json:"scope"`
	Src    string `json:"src"`  // container path
	Dest   string `json:"dest"` // host path written
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// ErrorResponse is the body of any non-2xx response.
type ErrorResponse struct {
	Error string `json:"error"`
}
