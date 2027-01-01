package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
	"github.com/spf13/cobra"

	"path/filepath"

	"github.com/aoos/dejima/internal/api"
	"github.com/aoos/dejima/internal/clientcfg"
	"github.com/aoos/dejima/internal/events"
	"github.com/aoos/dejima/internal/hostterm"
	"github.com/aoos/dejima/internal/link"
	"github.com/aoos/dejima/internal/localmodel"
	"github.com/aoos/dejima/internal/policy"
	"github.com/aoos/dejima/internal/providercreds"
	"github.com/aoos/dejima/internal/selfupdate"
	"github.com/aoos/dejima/internal/version"
	"github.com/aoos/dejima/internal/vmmem"
	"github.com/aoos/dejima/internal/wsl"
)

// newTUICmd is the interactive dashboard. Launched by `dejima` with no args.
// One-shot CLI verbs (`dejima ls`, etc.) continue to work for scripting.
func newTUICmd() *cobra.Command {
	var demo bool
	cmd := &cobra.Command{
		Use:    "tui",
		Short:  "Launch the interactive dashboard (default when run with no args).",
		Hidden: true, // not surfaced in `dejima --help`; users get it via bare `dejima`.
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTUI(cmd.Context(), demo)
		},
	}
	// --demo drives the dashboard from a synthetic fleet (no daemon) for the site
	// recordings: reproducible, secret-free, and animated. `!` stages the
	// action-gate scene. See strategy/tui-capture-runbook.md.
	cmd.Flags().BoolVar(&demo, "demo", false, "drive the dashboard from a synthetic fleet (for screen recordings; no daemon)")
	return cmd
}

// runTUI starts the bubbletea program; on Enter, it exits with a saved
// connect-to-this-island intent which the caller acts on after the TUI loop.
func runTUI(ctx context.Context, demo bool) error {
	c, err := client()
	if err != nil {
		return err
	}
	// The dashboard runs in a loop with attached sessions: normally an attach
	// quits the TUI into the raw bridge and a detach exits to the shell, but the
	// summon chord (Ctrl-\) ends a session with errSummonBand, which brings us
	// back here with the host-terminal band open instead of exiting.
	// The gateway forwards live HERE, not on the model, and outside the loop.
	// runTUI re-enters the dashboard with a freshly constructed model after every
	// attach session — a registry on tuiModel would be discarded each time, so
	// attaching to any agent would silently kill an open gateway UI. Deferred so
	// the context-cancelled path tears them down too.
	tunnels := newTunnelManager()
	defer tunnels.CloseAll()

	summonReturn := false
	for {
		m := initialTUIModel(c)
		m.tunnels = tunnels
		m.demo = demo
		if summonReturn {
			m.bandExpanded, m.bandFocused = true, true
		}
		finalRaw, rerr := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx)).Run()
		if rerr != nil {
			return rerr
		}
		final := finalRaw.(tuiModel)
		c = final.client // the switcher may have swapped the client mid-session

		var sessErr error
		switch {
		case final.connectShell != "":
			// A contained shell at the island (/workspace inside its container).
			sessErr = runInShellSession(ctx, c, final.connectShell, defaultLabel(), true)
		case final.connectTerminal != "":
			// Attach to a host terminal (uncontained shell on the daemon host).
			sessErr = runTerminalSession(ctx, c, final.connectTerminal, defaultLabel(), true)
		case final.connectTo != "":
			sessErr = runConnectFromTUI(ctx, c, final.connectTo, final.connectAgent)
		default:
			return nil // the user quit the dashboard — leave dejima
		}
		if errors.Is(sessErr, errSummonBand) {
			summonReturn = true
			continue // re-enter the dashboard with the band open
		}
		return sessErr // normal detach / error → exit to the shell, as before
	}
}

func runConnectFromTUI(ctx context.Context, c *api.Client, name, agentID string) error {
	info, err := c.GetIsland(ctx, name)
	if err != nil {
		return err
	}
	if info.Container != "running" {
		return fmt.Errorf("island %q is %s; `dejima wake %s` first", name, info.Container, name)
	}
	// Launched from the TUI, so the summon chord (Ctrl-\) can return there.
	return runSessionSummonable(ctx, c, name, agentID, defaultLabel())
}

// ---------------------------------------------------------------------------
// Model
// ---------------------------------------------------------------------------

type tuiModel struct {
	client *api.Client

	islands  []api.IslandInfo
	overview *api.OverviewResponse
	detail   *api.IslandInfo
	events_  []events.Event

	seededNoticeAt time.Time // timestamp of the last Claude auto-seed event surfaced (shown once, not per poll)

	// Setup-readiness snapshot (fetched once at Init) so the UI can warn about a
	// missing credential BEFORE an island is created rather than at first agent
	// attach. setupChecked guards against a false warning before the fetch lands.
	setupChecked   bool
	claudeSeeded   bool                // daemon can seed new islands with Claude creds
	agentKeyGap    map[string]bool     // agent type → requires an LLM provider key, none configured for it
	gatewayPorts   map[string]int      // agent type → its localhost gateway port (0/absent = no UI)
	agentProviders map[string][]string // agent type → the providers it supports (guided key step)

	selected int
	grouped  bool // group the island list by repo (toggled with `p`)
	// Multi-tenant ownership lens (P4, design/multi-tenant-ownership.md). callerOwner
	// / callerRole are the authenticated caller's own resolved owner id + role,
	// populated each poll from OverviewResponse (empty on a daemon predating the
	// model → filtering disabled, nothing hides). ownerLens toggles the host-owner's
	// view between just-mine and everyone's (`O`); the toggle is owner-only, since a
	// teammate's list is already owner-filtered server-side (P2).
	callerOwner string
	callerRole  string // "owner" | "operator" | "viewer" | "" (unknown)

	// localModels are the open-weights models actually pulled on the daemon host,
	// by curated alias. The header reads them (see localHeaderNote); the settings
	// sub-page keeps its own copy of the full status because it renders more than
	// the names. Fetched once at Init and refreshed by every localStatusMsg, so a
	// pull made on the settings page shows up on the header without a restart.
	localModels []string

	tipTick   int // advances each overview poll; drives the rotating header Tip line (see currentTip)
	ownerLens int // lensOwn (default) | lensAll
	width     int
	height    int
	lastError string
	// daemonHelp, when non-nil, is an actionable diagnosis of a *local*
	// daemon-unreachable failure (why dejimad isn't up + how to fix it). Computed
	// once when the connection error arrives — service.Detect() shells out, so it
	// must not run per render — and cleared the moment a list load succeeds.
	daemonHelp *daemonDiagnosis
	// sshHelp shows the full-pane façade setup guidance. A PANE, not a footer
	// line: renderFooterLeft truncates lastError at 60 chars, and the condensed
	// steps are ~180, so the guidance an operator got when opening an OpenClaw
	// console was cut off mid-command. See sshFacadeHelpPane.
	sshHelp        bool
	lastNotice     string // transient success hint (e.g. ssh setup); shown until replaced
	sshHost        string // resolved SSH-façade host (cached from overview; see overviewMsg)
	sshPort        string // resolved SSH-façade port
	sshResolvedFor string // the SSHAddr we last resolved, so we don't re-exec tailscale each frame
	latestRelease  string // newest published release tag (from GitHub; "" until fetched)
	latestNotes    string // the newest release's curated notes (for the update blurb)
	latestURL      string // the newest release's page URL ("view more")
	selfStamp      string // on-disk identity of this executable at startup
	updateCheckErr string // why the last release check failed ("" = it succeeded)
	clientUpdate   bool   // this CLI build is behind latestRelease
	daemonUpdate   bool   // the connected daemon is behind latestRelease
	connectTo      string // set on quit-to-connect; main() acts on this
	connectAgent   string // agent id to attach to alongside connectTo ("" = primary)
	// connectTerminal, when set on quit, attaches to a host terminal instead of
	// an island (a shell on the daemon host).
	connectTerminal string
	// connectShell, when set on quit, opens a contained shell at that island
	// (/workspace inside its container) — what Enter on an island row does.
	connectShell string

	// Host-terminal band (pinned above the island list). bandFocused implies
	// bandExpanded; collapsing clears both (auto-collapse on blur). bandSel is
	// the cursor within the expanded band (terminals, then the "+ new" row).
	bandExpanded bool
	bandFocused  bool
	bandSel      int
	terminals    []hostterm.Terminal // host terminals (empty unless the daemon enables them)
	confirm      *confirmPrompt
	menu         *actionMenu       // non-nil while the per-row action menu is open
	dirtyOps     map[string]string // name → "hibernating" etc. (transient hint)
	building     bool              // island image build in flight

	ticks int // tickMsg counter: drives footer-tip rotation + occasional voice re-check

	// gen identifies the current connection. It is bumped every time activeHost
	// changes, and every dashboard fetch stamps the value it was issued under, so
	// a reply from a daemon we have since switched away from can be dropped
	// instead of applied. Without it the previous server's islands reappear under
	// the new server's name — and, worse, clear the diagnosis explaining why the
	// new one is unreachable. See listMsg / overviewMsg / detailMsg.
	gen int

	help       bool            // help overlay visible (all key sections always shown)
	helpMore   bool            // help: the collapsible reference (glyphs + CLI) is expanded
	helpScroll int             // scroll offset (lines) for the help overlay
	creator    *creatorModel   // non-nil while the new-island flow is active
	switcher   *switcherModel  // non-nil while the connection switcher is open
	agentAdder *agentAdder     // non-nil while the add-agent flow is active
	expanded   map[string]bool // island name → agents-revealed (default: all expanded)

	activeHost   string            // current target: "" = local socket, else host:port
	activeLabel  string            // profile name for the active target, if known
	activeSource string            // where the target came from: "env" | "profile" | "local"
	detailScroll int               // scroll offset (lines) for the detail panel; reset on selection change
	skew         string            // client/daemon version-skew warning, or ""
	editor       string            // preferred Remote-SSH editor CLI ("" = auto-detect); from clientcfg
	settings     *settingsModel    // non-nil while the settings overlay is open
	resEditor    *resourceEditor   // non-nil while the per-island resources overlay is open
	spawnGrant   *spawnGrantEditor // non-nil while the per-island sub-agent-budget overlay is open
	modelEditor  *modelEditor      // non-nil while the per-agent model/provider/key overlay is open
	audit        *auditView        // non-nil while the audit-ledger viewer is open (opened with `A`)
	grants       *grantsView       // non-nil while the island-grants trust view is open (opened with `T`)
	scope        *scopeView        // non-nil while the Port scope-picker is open (opened with `P`)
	approvals    *approvalsView    // non-nil while the action-gate approvals overlay is open (opened with `V`)
	identity     *identityView     // non-nil while the visual-identity editor is open (opened with `i`)
	team         *teamView         // non-nil while the owner-only Team / invite overlay is open (opened with `I`)
	github       *githubView       // non-nil while the self-serve GitHub identity pane is open (settings → GitHub)
	secretsPane  *secretsView      // non-nil while the per-island Secrets pane is open
	importPane   *importView       // non-nil while the per-island Import files pane is open
	restartPane  *restartView      // non-nil while the "which agents to restart" checklist is open
	aggregate    *aggregateView    // non-nil while the host-utilization panel is open (opened with `%`)
	// tunnels is owned by runTUI and shared across dashboard re-entries; see
	// tunnelManager. Nil in tests that do not exercise gateway UIs.
	tunnels *tunnelManager
	// escSeqState/escSeqAt track a split escape sequence across keypresses, so a
	// terminal that delivers ESC [ A as three of them cannot fire the binding on
	// "A". nowFn is injected so the window is testable without sleeping. See
	// escseq.go.
	escSeqState int
	escSeqAt    time.Time
	nowFn       func() time.Time
	// keyLog records every received key when DEJIMA_KEYLOG is set. nil (and a
	// no-op) otherwise. See keylog.go.
	keyLog *keyLogger
	// observed is the observed-agent collection: agents Dejima can SEE and cannot
	// STOP, running outside every island. nil means we have not (or could not)
	// load it, which renders NOTHING — deliberately distinct from a loaded
	// response with no agents. A daemon that is unreachable or too old to serve
	// the endpoint must never be able to tell the operator that no ungated agents
	// exist. See tui_observed.go.
	observed *api.ObservedAgentsResponse
	// pendingActions is the polled queue of cross-island actions awaiting approval
	// (action gate, Lane 5 P3). Drives the announcement-bar badge; empty when the
	// gate is unused/disabled. See tui_approvals.go.
	pendingActions []link.ActionRequest
	// policyRules are the active auto-approve rules, loaded when the approvals
	// overlay opens (and after a mutation) — not polled. See tui_approvals.go.
	policyRules []policy.Rule
	// demo drives the dashboard from a synthetic fleet (tui_demo.go) instead of a
	// live daemon — for reproducible, secret-free site recordings. demoTick
	// advances each poll so the fleet's agent states churn on screen.
	// demoApprovals stages the action-gate scene (pending actions + badge),
	// toggled with `!` so the hero fleet shot stays clean until you want it.
	demo          bool
	demoTick      int
	demoApprovals bool
	// updateError is a STICKY client/daemon self-update failure, shown in the
	// header announcement until the next update attempt or an explicit dismiss
	// (esc). Distinct from lastError, which routine 2s polls clear — an update
	// failure that vanished in 2s is exactly the bug #22's reporting was meant to
	// kill, so it gets its own non-transient slot.
	updateError string
	// updateApplied is a GREEN, self-fading success banner (e.g. the daemon
	// updated and is restarting itself — no user action needed). It clears on a
	// fade tick keyed by applyToken so a newer banner is never wiped early.
	updateApplied string
	applyToken    int
	// restartPending is an ORANGE, sticky banner for an update that landed but
	// needs the user to act before it takes effect — the client binary updated,
	// but this running process is still the old one until they relaunch. Stays
	// until restart or an explicit [esc] dismiss.
	restartPending string
	// imageBuiltPending is an ORANGE, sticky banner for a finished island image
	// build. Same "landed but needs the user to act" shape as restartPending: the
	// new image exists, but every running island keeps its old one until it's
	// recreated onto the new image, so the build is only half the job. Success used
	// to be rendered NOWHERE (the footer's ⏳ just vanished), which left no way to
	// tell a finished build from a build that never started. Sticky until [esc].
	imageBuiltPending string
	// updating is a BLUE in-progress banner shown while an update command is
	// running — a daemon source update does `git pull && make install` (tens of
	// seconds) before it restarts, and without this the TUI looks frozen between
	// the keypress and the result. Set when the update command fires, cleared by
	// its result (applied / restart-pending / error).
	updating string
}

type confirmPrompt struct {
	verb   string // "purge", "reset", "remove-agent"
	island string
	agent  string // for "remove-agent"
	answer string
	force  bool // for "update-daemon": apply even with terminals attached
	// strict escalates a y/n gate to typing the target's id, for the case where
	// the same action costs more than usual — restarting an agent that is
	// mid-task throws away the turn it's working on. Decided when the prompt is
	// built, so confirmExpectation stays a pure function of the prompt.
	strict bool
}

// actionMenu is the per-row context menu (opened with ⏎ on an island/agent/
// terminal row). It's a discoverability + decluttering layer, NOT a new code
// path: every item carries the single-key accelerator it maps to, and choosing
// it simply re-dispatches that key through handleKey — so the menu and the
// hotkeys can never drift, and power users keep pressing h/w/r/d directly while
// the footer no longer has to advertise all of them.
type actionMenu struct {
	title string
	items []actionMenuItem
	sel   int
	row   treeRow // the row the menu was opened on; re-anchored to on dispatch
	// global marks a menu not anchored to a list row (the Server menu [H]): its
	// items act on the host/daemon, not the highlighted island, so chooseMenuItem
	// skips the row re-anchor that per-row menus need.
	global bool
}

type actionMenuItem struct {
	label  string // human label, e.g. "Hibernate"
	key    string // the accelerator this dispatches, e.g. "h" (empty when open is set)
	danger bool   // destructive — rendered in alarm color
	// disabled greys the item out and makes it un-selectable (e.g. "daemon up to
	// date" — shown for context, but there's nothing to do).
	disabled bool
	// open, when set, is a menu-only action with no global hotkey — chooseMenuItem
	// calls it directly (after re-anchoring) instead of re-dispatching a key.
	open func(tuiModel) (tea.Model, tea.Cmd)
	// nav marks a level-navigation button (e.g. "Dejima settings", "Island
	// settings") rendered at the top of the menu above a separator — it moves
	// between the Dejima/island/agent settings levels rather than acting on a row.
	nav bool
	// boundary marks the things you do TO an island from OUTSIDE it: putting
	// files in, putting secrets in. Everything else in this menu configures the
	// island. They group together at the top under a double rule, because
	// "crosses the containment boundary" is the distinction the whole product is
	// organised around — the grants pane draws the same line — and burying them
	// among settings makes them read as settings.
	boundary bool
}

func initialTUIModel(c *api.Client) tuiModel {
	host, label, source := resolveTarget()
	cfg, _ := clientcfg.Load()
	m := tuiModel{
		client:       c,
		nowFn:        time.Now,
		keyLog:       openKeyLog(),
		dirtyOps:     map[string]string{},
		expanded:     map[string]bool{},
		activeHost:   host,
		activeLabel:  label,
		activeSource: source,
		editor:       cfg.Editor,
		// Remember which copy of the binary we started from, so an out-of-band
		// replacement (make install, a package manager, another terminal) can be
		// noticed and reported as "restart" rather than as an available update.
		selfStamp: selfBinaryStamp(),
	}
	// One-time, gentle nudge for Apple Terminal users (no agent tabs, no OSC 52
	// clipboard). macTermNudge persists a marker the first time it fires, so this
	// surfaces once and then stays quiet.
	if note := macTermNudge(); note != "" {
		m.lastNotice = note
	}
	return m
}

// settingsModel is the general-settings overlay (opened with 's'). It's a small
// two-level menu: a top page of preferences (editor, group-by-repo, connection
// target) and an editor sub-page. Global, infrequent controls live here instead
// of each owning a footer hotkey.
type settingsModel struct {
	page settingsPage
	sel  int
	// Local-models sub-page state, fetched async when the page opens.
	localStatus *localmodel.Status
	localErr    string
	// localActs are the runnable rows derived from localStatus — there is
	// nothing to move through until the status lands, and what's offered
	// depends on it (install a missing backend, pull the recommended model).
	localActs   []localAction
	localNotice string // outcome of the last action run from this page
	// Provider-keys sub-page. provCreds is what the daemon holds; provCands is
	// every provider an agent COULD use, so the page can offer one that has no
	// key yet — ListProviderCredentials returns nothing at all on a fresh daemon,
	// and a page that lists only what exists can never add the first key.
	provCreds  []providercreds.Meta
	provCands  []string
	provErr    string
	provSel    int
	provInput  string
	provBusy   bool
	provNotice string
}

type settingsPage int

const (
	settingsTop       settingsPage = iota // the preferences list
	settingsEditor                        // the editor radio sub-page
	settingsLocal                         // the local-models status sub-page
	settingsProviders                     // LLM provider keys: list, add, rotate
	settingsTerminal                      // the default-terminal radio sub-page
)

type editorChoice struct {
	label string // shown to the user
	cmd   string // CLI command stored in clientcfg.Editor ("" = auto-detect)
}

var editorChoices = []editorChoice{
	{"Auto-detect (first found)", ""},
	{"VS Code", "code"},
	{"Cursor", "cursor"},
	{"Windsurf", "windsurf"},
	{"Antigravity", "antigravity"},
	{"VS Code Insiders", "code-insiders"},
}

// switchKey is the accelerator for the connection switcher: both the key
// handleKey binds and the key the header prints. One constant, because the two
// drifting apart is exactly what went wrong — `s` switched servers, then became
// the row menu, and the header kept advertising it for another release.
const switchKey = "C"

// terminalChoices is the "Default terminal" radio: which terminal to spawn
// agent/host windows into (stored as clientcfg.Terminal; "" = auto-detect from
// $TERM_PROGRAM). DEJIMA_TERMINAL overrides it at runtime.
var terminalChoices = []editorChoice{
	{"Auto-detect", ""},
	{"Ghostty", "ghostty"},
	{"iTerm2", "iterm"},
	{"WezTerm", "wezterm"},
	{"kitty", "kitty"},
	{"Apple Terminal", "terminal"},
}

func terminalIndex(v string) int {
	for i, c := range terminalChoices {
		if c.cmd == v {
			return i
		}
	}
	return 0
}

// settingsTopLen is the number of rows on the top preferences page.
const settingsTopLen = 11 // editor · group-by-repo · connection target · github · team · check-for-updates · update · local models · provider keys · terminal · ssh access
// NB: voice dictation was row 6; it is roadmapped, not wired — see docs/roadmap.md.

func (m tuiModel) openSettings() tuiModel {
	m.settings = &settingsModel{page: settingsTop}
	return m
}

func editorIndex(cmd string) int {
	for i, c := range editorChoices {
		if c.cmd == cmd {
			return i
		}
	}
	return 0
}

// settingsKey drives the settings overlay.
func (m tuiModel) settingsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	s := m.settings
	rows := settingsTopLen
	switch s.page {
	case settingsEditor:
		rows = len(editorChoices)
	case settingsLocal:
		rows = len(s.localActs) // only the actions the current status allows
	case settingsTerminal:
		rows = len(terminalChoices)
	}
	// The provider-keys page owns its keys entirely: j, k and q are legal
	// characters in an API key, and the shared handling below would eat them as
	// cursor movement and "close". agentAdderKeyStep solves the same problem the
	// same way — navigate with arrows, delegate early.
	if s.page == settingsProviders {
		return m.settingsProvidersKey(msg)
	}
	switch msg.String() {
	case "esc", "ctrl+[", "q", "ctrl+c", "left", "h":
		if s.page == settingsEditor || s.page == settingsLocal || s.page == settingsProviders || s.page == settingsTerminal { // back to the top page, don't close
			s.page, s.sel = settingsTop, 0
			return m, nil
		}
		m.settings = nil
		return m, nil
	case "j", "down":
		if s.sel < rows-1 {
			s.sel++
		}
		return m, nil
	case "k", "up":
		if s.sel > 0 {
			s.sel--
		}
		return m, nil
	case "enter", "right", "l", " ":
		switch s.page {
		case settingsTop:
			switch s.sel {
			case 0: // Preferred editor → sub-page
				s.page, s.sel = settingsEditor, editorIndex(m.editor)
				return m, nil
			case 1: // Toggle group-by-repo (stays open)
				return m.toggleGrouped(), nil
			case 2: // Connection target → reuse the existing switcher overlay
				m.settings = nil
				return m.openSwitcher()
			case 3: // GitHub → the self-serve identity pane (account/identity, grouped
				// with Team below)
				m.settings = nil
				return m.openGithubView()
			case 4: // Team & invites → the owner-only Team overlay (same as `I`)
				m.settings = nil
				return m.openTeamView()
			case 5: // Check for updates (re-poll GitHub) — stays open; line refreshes
				m.lastNotice = "checking for updates…"
				return m, tea.Batch(fetchLatestReleaseCmd(), checkSelfBinaryCmd(m.selfStamp), m.fetchOverviewCmd())
			case 6: // Update — same flow as 'u'/'U': client first, then the daemon (the
				// daemon update goes through the fleet-wide-restart warning + gate).
				m.settings = nil
				m.updateError = ""
				if m.clientUpdate {
					m.confirm = &confirmPrompt{verb: "update-client"}
				} else if m.daemonUpdate {
					m.confirm = &confirmPrompt{verb: "update-daemon"}
				} else {
					m.lastNotice = "already up to date"
				}
				return m, nil
			case 9: // Default terminal → radio sub-page
				cfg, _ := clientcfg.Load()
				s.page, s.sel = settingsTerminal, terminalIndex(cfg.Terminal)
				return m, nil
			case 8: // Provider keys → list + set/rotate (fetched async)
				s.page, s.sel = settingsProviders, 0
				s.provCreds, s.provCands, s.provErr = nil, nil, ""
				s.provSel, s.provInput, s.provBusy, s.provNotice = 0, "", false, ""
				return m, m.fetchProviderCredsCmd()
			case 7: // Local models → read-only status sub-page (fetched async)
				s.page, s.sel = settingsLocal, 0
				s.localStatus, s.localErr = nil, ""
				return m, m.fetchLocalStatusCmd()
			case 10: // SSH access → the same account-wide setup the [H] menu arms
				m.settings = nil
				return m.startSSHSetup()
			}
			return m, nil
		case settingsTerminal:
			// Choose a terminal + persist, then back to the top page.
			choice := terminalChoices[s.sel]
			cfg, _ := clientcfg.Load()
			cfg.Terminal = choice.cmd
			if err := clientcfg.Save(cfg); err != nil {
				m.lastError = "couldn't save settings: " + err.Error()
			} else if choice.cmd == "" {
				m.lastNotice = "terminal: auto-detect"
			} else {
				m.lastNotice = "terminal set to " + choice.label
			}
			s.page, s.sel = settingsTop, 0
			return m, nil
		case settingsEditor:
			// Choose an editor + persist, then back to the top page.
			choice := editorChoices[s.sel]
			m.editor = choice.cmd
			cfg, _ := clientcfg.Load()
			cfg.Editor = choice.cmd
			if err := clientcfg.Save(cfg); err != nil {
				m.lastError = "couldn't save settings: " + err.Error()
			} else if choice.cmd == "" {
				m.lastNotice = "editor: auto-detect"
			} else {
				m.lastNotice = "editor set to " + choice.label
			}
			s.page, s.sel = settingsTop, 0
			return m, nil
		case settingsLocal:
			if s.sel < 0 || s.sel >= len(s.localActs) {
				return m, nil
			}
			s.localNotice = ""
			return m, runLocalActionCmd(s.localActs[s.sel])
		}
		return m, nil
	}
	return m, nil
}

// localAction is a runnable row on the local-models sub-page. Each one shells
// out to the matching `dejima local …` subcommand rather than calling the API
// from here: install may have to run the backend's own installer on THIS
// machine, with a terminal for its sudo prompt (see installLocalBackendHere),
// and a pull streams a multi-GB progress bar. tea.ExecProcess hands the child
// the real terminal and takes it back afterwards, so both behave exactly as
// they do from a shell — which is also why neither is reimplemented here.
type localAction struct {
	label string   // the row
	verb  string   // names the action in the outcome notice
	args  []string // argv after the dejima binary
}

// localActions derives the runnable rows from the backend status. Everything
// not listed stays CLI-only (`dejima local rm`, `dejima local off`): those are
// destructive or rare, and this page is the setup path.
func localActions(ls *localmodel.Status) []localAction {
	if ls == nil {
		return nil
	}
	backend := string(ls.Backend)
	if backend == "" {
		backend = "the backend"
	}
	if !ls.Installed {
		// Nothing else is possible until the backend exists on the host.
		return []localAction{{
			label: "Install " + backend + " on the host",
			verb:  "install",
			args:  []string{"local", "install"},
		}}
	}
	// EVERY catalog model that is not already pulled, not just the recommended
	// one. The recommendation is right for the host it was computed for and is
	// no help to an operator who wants the small model for autocomplete, or
	// whose box sits between two entries — and they had to go read `dejima local
	// ls` to learn the handles. The recommended row is still marked as such and
	// still sorts where the catalog puts it. See tui_localmodels.go.
	acts := localModelActions(ls)
	// Installing an already-installed backend is just provider registration —
	// the path back for a host where someone installed the backend by hand, or
	// where `dejima local off` deregistered it. See handleLocalInstall.
	acts = append(acts, localAction{
		label: "Register the `local` provider with the daemon",
		verb:  "register",
		args:  []string{"local", "install"},
	})
	return acts
}

// localModelPulled reports whether a curated model is already on the host,
// matching either the alias the catalog knows it by or the backend ref.
func localModelPulled(ls *localmodel.Status, m localmodel.Model) bool {
	for _, got := range ls.Models {
		if got.Ref == m.Ref || (got.Alias != "" && got.Alias == m.Alias) {
			return true
		}
	}
	return false
}

// localActionMsg reports that a local-models action finished (or couldn't be
// started at all).
type localActionMsg struct {
	verb string
	err  error
}

// runLocalActionCmd suspends the TUI, runs `dejima <args…>` on the real
// terminal, and resumes. DEJIMA_PAUSE_AFTER keeps the child's last screen up
// until Enter — without it the installer's summary (or its error) is wiped by
// the redraw the moment it exits.
func runLocalActionCmd(act localAction) tea.Cmd {
	exe, err := os.Executable()
	if err != nil {
		return func() tea.Msg { return localActionMsg{verb: act.verb, err: err} }
	}
	c := exec.Command(exe, act.args...)
	c.Env = append(os.Environ(), "DEJIMA_PAUSE_AFTER=1")
	return tea.ExecProcess(c, func(err error) tea.Msg {
		return localActionMsg{verb: act.verb, err: err}
	})
}

// localStatusMsg carries the managed local-model status into the settings
// overlay's Local-models sub-page.
type localStatusMsg struct {
	status *localmodel.Status
	err    error
}

// fetchLocalStatusCmd loads the local-model backend status for the sub-page.
func (m tuiModel) fetchLocalStatusCmd() tea.Cmd {
	c := m.client
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		st, err := c.LocalStatus(ctx)
		return localStatusMsg{status: st, err: err}
	}
}

// toggleGrouped flips repo-grouping and re-anchors the cursor on the island it
// was on (rows reorder). Shared by the settings toggle and the `p` accelerator.
func (m tuiModel) toggleGrouped() tuiModel {
	anchor := m.selectedName()
	m.grouped = !m.grouped
	if anchor != "" {
		for i, row := range m.visibleRows() {
			if row.kind == rowIsland && row.island == anchor {
				m.selected = i
				break
			}
		}
	}
	return m
}

// toggleOwnerLens flips the ownership view between just-yours and all islands,
// re-anchoring the cursor on the island it was on (rows change) and clamping into
// the new, possibly-shorter list.
func (m tuiModel) toggleOwnerLens() tuiModel {
	anchor := m.selectedName()
	if m.ownerLens == lensAll {
		m.ownerLens = lensOwn
	} else {
		m.ownerLens = lensAll
	}
	m.selected = 0
	if anchor != "" {
		for i, row := range m.visibleRows() {
			if row.kind == rowIsland && row.island == anchor {
				m.selected = i
				break
			}
		}
	}
	if n := len(m.visibleRows()); m.selected >= n {
		m.selected = n - 1
	}
	if m.selected < 0 {
		m.selected = 0
	}
	return m
}

// ---------------------------------------------------------------------------
// Messages
// ---------------------------------------------------------------------------

type tickMsg time.Time

// The dashboard fetches carry the connection generation they were issued for.
//
// Without it, switching targets leaves a window in which an in-flight request to
// the OLD daemon (up to its 8s timeout, and the poll fires every 2s) lands after
// the switch and is applied as if fresh — repopulating the previous server's
// islands under the new server's name, clearing lastError, and wiping the
// daemon diagnosis. Nothing about a bare `listMsg` says which daemon produced
// it, so the handler cannot tell. See tuiModel.gen.
type listMsg struct {
	gen     int
	islands []api.IslandInfo
}
type terminalsMsg []hostterm.Terminal
type overviewMsg struct {
	gen int
	ov  *api.OverviewResponse
}
type detailMsg struct {
	gen    int
	info   *api.IslandInfo
	events []events.Event
}
type errMsg struct{ err error }
type opCompleteMsg struct {
	name   string
	verb   string
	err    error
	notice string // optional success notice to surface (e.g. an auto-renamed label)
	// agent carries the target of a per-agent op, so a guard rejection can arm a
	// follow-up confirm for the SAME agent rather than the highlighted row (which
	// a refresh may have moved out from under the operator).
	agent string
}

// renameNotice returns an operator notice when the daemon auto-incremented a
// requested agent label that collided ("build" taken → "build-2"), or "" when
// the label landed as typed. Case-insensitive (a pure-casing match isn't
// flagged) and an empty requested label is never deduped — matching the
// daemon's UniqueAgentLabel rules. The response label is the source of truth.
func renameNotice(requested, final string) string {
	if strings.TrimSpace(requested) == "" || strings.EqualFold(requested, final) {
		return ""
	}
	return fmt.Sprintf("'%s' was taken — named it %s", requested, final)
}

type imageBuildDoneMsg struct{ err error }
type terminalCreatedMsg struct {
	id  string
	err error
}
type terminalRemovedMsg struct{ err error }

func tickCmd() tea.Cmd {
	return tea.Tick(2*time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// updateNoticeTTL is how long a green "updated" banner shows before it fades.
const updateNoticeTTL = 5 * time.Second

// updateNoticeFadedMsg fires updateNoticeTTL after a green success banner is
// set; token identifies which banner armed it, so a fade can't wipe a newer one.
type updateNoticeFadedMsg struct{ token int }

func fadeUpdateNoticeCmd(token int) tea.Cmd {
	return tea.Tick(updateNoticeTTL, func(time.Time) tea.Msg { return updateNoticeFadedMsg{token} })
}

// showUpdateApplied arms a self-fading green success banner, clearing any
// competing update banners, and returns the fade command to schedule.
func (m *tuiModel) showUpdateApplied(msg string) tea.Cmd {
	m.applyToken++
	m.updateApplied = msg
	m.restartPending = ""
	m.updateError = ""
	return fadeUpdateNoticeCmd(m.applyToken)
}

// releaseCheckInterval is how often the TUI re-polls GitHub for a newer release
// while it's open, so a release that drops mid-session surfaces on its own. Kept
// long — the GitHub API rate-limits unauthenticated callers, and a fresh release
// is not urgent — but short enough to catch one within a working day.
const releaseCheckInterval = 6 * time.Hour

// releaseTickMsg fires on releaseCheckInterval to trigger a background re-poll;
// distinct from the 2s tickMsg so the rate-limited release check stays slow.
type releaseTickMsg time.Time

func releaseTickCmd() tea.Cmd {
	return tea.Tick(releaseCheckInterval, func(t time.Time) tea.Msg { return releaseTickMsg(t) })
}

func (m tuiModel) fetchListCmd() tea.Cmd {
	gen := m.gen
	if m.demo {
		tick := m.demoTick
		return func() tea.Msg { return listMsg{gen: gen, islands: demoIslands(tick)} }
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		list, err := m.client.ListIslands(ctx)
		if err != nil {
			return errMsg{err}
		}
		return listMsg{gen: gen, islands: list}
	}
}

func (m tuiModel) fetchOverviewCmd() tea.Cmd {
	gen := m.gen
	if m.demo {
		tick := m.demoTick
		return func() tea.Msg { return overviewMsg{gen: gen, ov: demoOverview(tick)} }
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		o, err := m.client.Overview(ctx)
		if err != nil {
			return errMsg{err}
		}
		return overviewMsg{gen: gen, ov: o}
	}
}

// fetchTerminalsCmd loads host terminals, but only once the daemon has said it
// offers them (avoids a 403 on every poll when the feature is off).
func (m tuiModel) fetchTerminalsCmd() tea.Cmd {
	if !m.hostTerminalsAvailable() {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		ts, err := m.client.ListTerminals(ctx)
		if err != nil {
			return errMsg{err}
		}
		return terminalsMsg(ts)
	}
}

func (m tuiModel) createTerminalCmd(label string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		t, err := m.client.CreateTerminal(ctx, label)
		if err != nil {
			return terminalCreatedMsg{err: err}
		}
		return terminalCreatedMsg{id: t.ID}
	}
}

func (m tuiModel) removeTerminalCmd(id string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return terminalRemovedMsg{err: m.client.DeleteTerminal(ctx, id)}
	}
}

func (m tuiModel) fetchDetailCmd(name string) tea.Cmd {
	if name == "" {
		return nil // e.g. the trailing "+ new island" row has no island
	}
	gen := m.gen
	if m.demo {
		tick := m.demoTick
		return func() tea.Msg {
			if info, ok := demoIsland(name, tick); ok {
				return detailMsg{gen: gen, info: info}
			}
			return nil
		}
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		info, err := m.client.GetIsland(ctx, name)
		if err != nil {
			return errMsg{err}
		}
		evs, _ := m.client.IslandEvents(ctx, name)
		return detailMsg{gen: gen, info: info, events: evs}
	}
}

// ---------------------------------------------------------------------------
// Update
// ---------------------------------------------------------------------------

func (m tuiModel) Init() tea.Cmd {
	// Title the dashboard's own terminal tab "dejima" (session tabs it spawns are
	// titled "<island>-<agent>"); see openAgentWindow.
	if m.demo {
		// No daemon, no setup-readiness or update checks — just the synthetic
		// fleet, polled on the tick so it animates. Keeps recordings clean.
		return tea.Batch(tea.SetWindowTitle("dejima"), m.fetchListCmd(), m.fetchOverviewCmd(), m.fetchPendingActionsCmd(), tickCmd())
	}
	// fetchLocalStatusCmd is here, not on the tick: what is pulled on the host
	// changes when someone pulls a model, and the two ways that happens from here
	// (the settings page, `dejima local pull`) both end in a localStatusMsg. Once
	// at startup is enough, and it keeps a per-tick shell-out off the daemon.
	return tea.Batch(tea.SetWindowTitle("dejima"), m.fetchListCmd(), m.fetchOverviewCmd(), m.fetchObservedCmd(), m.fetchSetupReadinessCmd(), m.fetchLocalStatusCmd(), fetchLatestReleaseCmd(), tickCmd(), releaseTickCmd())
}

// latestReleaseMsg carries the newest published release tag, or the reason the
// check failed. Both matter: an empty tag with no reason is indistinguishable
// from "you're on the latest", which is how a rate-limited check came to report
// "already up to date" while silently knowing nothing.
type latestReleaseMsg struct {
	latest string
	notes  string // the release body — source of the update blurb
	url    string // the release page — "view more"
	err    error
}

// fetchLatestReleaseCmd queries GitHub for the latest release tag. Run sparingly
// (Init, manual refresh, and the slow releaseCheckInterval re-poll), never on the
// 2s tick — the GitHub API rate-limits unauthenticated callers.
func fetchLatestReleaseCmd() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		info, err := selfupdate.LatestReleaseInfo(ctx)
		if err != nil {
			return latestReleaseMsg{err: err}
		}
		return latestReleaseMsg{latest: info.Tag, notes: info.Notes, url: info.URL}
	}
}

// selfBinaryStamp identifies the on-disk copy of the running executable, so a
// replacement underneath us is detectable. Empty when it can't be read.
func selfBinaryStamp() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = resolved
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", fi.Size(), fi.ModTime().UnixNano())
}

// selfBinaryChangedMsg reports that the executable on disk is no longer the one
// this process was started from.
type selfBinaryChangedMsg struct{}

// checkSelfBinaryCmd compares the on-disk executable against the stamp taken at
// startup. A running process keeps its compiled-in version forever, so after an
// out-of-band update (make install, a package manager, another terminal) the TUI
// would go on reporting the OLD version and offering to "update" a client that
// is already current — and re-download it. Noticing the swap lets it say
// "restart" instead, which is the only thing that actually helps.
func checkSelfBinaryCmd(startStamp string) tea.Cmd {
	return func() tea.Msg {
		if startStamp == "" {
			return nil
		}
		if now := selfBinaryStamp(); now != "" && now != startStamp {
			return selfBinaryChangedMsg{}
		}
		return nil
	}
}

// daemonUpdateAvailable reports whether the connected daemon is behind latest.
func daemonUpdateAvailable(latest string, o *api.OverviewResponse) bool {
	if latest == "" || o == nil || o.DaemonVersion == "" {
		return false
	}
	return selfupdate.Evaluate(o.DaemonVersion, latest, selfupdate.ModeSource).UpdateAvailable
}

// clientUpdatedMsg is the result of an in-TUI client self-update.
type clientUpdatedMsg struct {
	version string
	err     error
}

// applyClientUpdateCmd downloads + verifies + replaces this binary (release
// installs only). Network IO, so it runs as a command off the UI loop.
func applyClientUpdateCmd(ver string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		err := selfupdate.ApplyReleaseSelf(ctx, ver, io.Discard)
		return clientUpdatedMsg{version: ver, err: err}
	}
}

// daemonUpdateVerifyMsg carries what the daemon reports about itself once it is
// back, after an update whose response we never got to read.
type daemonUpdateVerifyMsg struct {
	version string
	want    string
	err     error
}

// verifyDaemonUpdateCmd waits for the restarted daemon and asks its version.
//
// This exists because the SUCCESS PATH OF A DAEMON UPDATE LOOKS LIKE A NETWORK
// FAILURE: the daemon replaces its binary and restarts, which is the whole
// point, and the connection carrying the response dies as a direct consequence.
// A client that reports the transport error tells the operator their update
// failed at the exact moment it worked.
func (m tuiModel) verifyDaemonUpdateCmd(want string) tea.Cmd {
	c := m.client
	return func() tea.Msg {
		// Poll rather than sleep-once: a restart takes as long as it takes, and
		// on WSL the transport has to re-establish a subprocess as well.
		for attempt := 0; attempt < 20; attempt++ {
			time.Sleep(3 * time.Second)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			o, err := c.Overview(ctx)
			cancel()
			if err == nil && o != nil && o.DaemonVersion != "" {
				return daemonUpdateVerifyMsg{version: o.DaemonVersion, want: want}
			}
		}
		return daemonUpdateVerifyMsg{want: want, err: errDaemonNeverReturned}
	}
}

// errDaemonNeverReturned distinguishes "the daemon did not come back" from "it
// came back on the old version". Those have different causes and different
// remedies, and collapsing them is how a diagnosis names the wrong thing.
var errDaemonNeverReturned = errors.New("the daemon did not come back after restarting")

// daemonUpdatedMsg is the result of asking the daemon to update itself.
type daemonUpdatedMsg struct {
	resp *api.AdminUpdateResponse
	err  error
}

// updateDaemonCmd asks the daemon to update + restart itself. The daemon now
// builds/installs the new binary synchronously (so failures come back as real
// errors) and only restarts afterward — so this can take as long as a `make
// install`; the timeout is generous. The Applying flag confirms the install
// succeeded and the restart has begun.
func (m tuiModel) updateDaemonCmd(force bool) tea.Cmd {
	c := m.client
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		resp, err := c.DaemonUpdate(ctx, true, force)
		return daemonUpdatedMsg{resp: resp, err: err}
	}
}

func (m tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case tea.KeyMsg:
		// Recorded BEFORE any handling, so the log shows what the terminal sent
		// rather than what we made of it — the whole point is to settle whether
		// escape sequences arrive intact. No-op unless DEJIMA_KEYLOG is set.
		m.keyLog.record(msg)
		return m.handleKey(msg)

	case tickMsg:
		m.ticks++
		if m.demo {
			m.demoTick++ // advance the synthetic fleet so agent states churn on screen
		}
		cmds := []tea.Cmd{tickCmd(), m.fetchListCmd(), m.fetchOverviewCmd(), m.fetchPendingActionsCmd()}
		if c := m.fetchObservedCmd(); c != nil {
			cmds = append(cmds, c)
		}
		if name := m.selectedName(); name != "" {
			cmds = append(cmds, m.fetchDetailCmd(name))
		}
		if c := m.fetchTerminalsCmd(); c != nil {
			cmds = append(cmds, c)
		}
		return m, tea.Batch(cmds...)

	case pendingActionsMsg:
		m.pendingActions = msg
		if m.approvals != nil && m.approvals.sel >= len(msg) {
			m.approvals.sel = max(0, len(msg)-1)
		}
		return m, nil

	case policyRulesMsg:
		m.policyRules = msg
		if m.approvals != nil {
			if m.approvals.ruleSel >= len(msg) {
				m.approvals.ruleSel = max(0, len(msg)-1)
			}
			if len(msg) == 0 && m.approvals.focus == focusRules {
				m.approvals.focus = focusPending // nothing left to act on
			}
		}
		return m, nil

	case releaseTickMsg:
		// Re-poll GitHub and re-arm the slow ticker. The result (latestReleaseMsg)
		// recomputes clientUpdate/daemonUpdate, so a release that dropped mid-
		// session lights up the announcement bar without an R or a relaunch.
		return m, tea.Batch(releaseTickCmd(), fetchLatestReleaseCmd(), checkSelfBinaryCmd(m.selfStamp))

	case terminalsMsg:
		m.terminals = msg
		m.lastError = ""
		if n := m.rowCount(); m.selected >= n && n > 0 {
			m.selected = n - 1
		}
		// Keep the band cursor in range when a terminal is added/removed.
		if m.bandSel >= m.bandRowCount() {
			m.bandSel = m.bandRowCount() - 1
		}
		return m, nil

	case terminalCreatedMsg:
		if msg.err != nil {
			m.lastError = msg.err.Error()
			return m, nil
		}
		if canOpenNewWindow() {
			// Open the new host shell in its own window/tab and keep the dashboard
			// up; refresh the band so the new terminal shows in the list.
			if err := m.openHostTermWindow(msg.id, ""); err != nil {
				m.lastError = err.Error()
			}
			return m, m.fetchTerminalsCmd()
		}
		m.connectTerminal = msg.id // no new-window backend: attach to the freshly created terminal in place
		return m, tea.Quit

	case terminalRemovedMsg:
		if msg.err != nil {
			m.lastError = msg.err.Error()
		}
		return m, m.fetchTerminalsCmd()

	case listMsg:
		// A reply from a daemon we have since switched away from. Applying it would
		// repaint the previous server's islands under the new server's name and,
		// because of the two lines below, clear the very diagnosis explaining why
		// the new target is unreachable.
		if msg.gen != m.gen {
			return m, nil
		}
		m.islands = sortIslands(msg.islands)
		m.lastError = ""
		m.daemonHelp = nil // a successful load means the daemon is back
		if n := m.rowCount(); m.selected >= n {
			m.selected = n - 1
		}
		if m.selected < 0 {
			m.selected = 0
		}
		if name := m.selectedName(); name != "" && (m.detail == nil || m.detail.Name != name) {
			return m, m.fetchDetailCmd(name)
		}
		return m, nil

	case deviceStartedMsg:
		mm, cmd := m.applyDeviceStarted(msg)
		return mm, cmd

	case devicePolledMsg:
		mm, cmd := m.applyDevicePolled(msg)
		return mm, cmd

	case ghConnectedMsg:
		mm, cmd := m.applyGhConnected(msg)
		return mm, cmd

	case devicePollTickMsg:
		// Only the flow this tick was scheduled for may act on it: a tick from a
		// cancelled sign-in must not drive the one that replaced it.
		if m.github != nil && m.github.connect != nil && m.github.connect.sessionID == msg.sessionID {
			return m, m.pollDeviceFlowCmd(m.github.connect)
		}
		return m, nil

	case observedMsg:
		if msg.gen != m.gen {
			return m, nil // stale: issued against a target we've switched away from
		}
		m.observed = msg.resp
		return m, nil

	case overviewMsg:
		if msg.gen != m.gen {
			return m, nil // stale: issued against a target we've switched away from
		}
		ov := msg.ov
		m.overview = ov
		m.tipTick++ // rotate the header Tip line on the poll cadence
		if ov != nil {
			// The caller's own identity (multi-tenant "who am I") drives the
			// ownership lens: callerOwner is what the your-islands view filters to,
			// callerRole gates the own/all toggle to the host owner.
			m.callerOwner, m.callerRole = ov.Owner, ov.Role
			m.skew = versionSkew(ov.DaemonVersion, ov.APIVersion)
			// Resolve the SSH endpoint once per distinct addr (endpointFromAddr
			// may exec `tailscale`), not every render, so the detail panel can
			// show a connect string cheaply.
			if ov.SSHAddr != "" && ov.SSHAddr != m.sshResolvedFor {
				if h, p, err := endpointFromAddr(ov.SSHAddr, m.client.DaemonHost()); err == nil {
					m.sshHost, m.sshPort, m.sshResolvedFor = h, p, ov.SSHAddr
				}
			}
			m.daemonUpdate = daemonUpdateAvailable(m.latestRelease, ov)
		}
		return m, m.fetchTerminalsCmd() // nil (no-op) unless host terminals are on

	case setupReadinessMsg:
		m.setupChecked = true
		m.claudeSeeded = msg.claudeSeeded
		m.agentKeyGap = msg.keyGap
		m.gatewayPorts = msg.gatewayPort
		m.agentProviders = msg.providers
		return m, nil

	case selfBinaryChangedMsg:
		// The binary was replaced out of band; this process is now the stale one.
		// Offering another update would re-download what is already installed.
		m.clientUpdate = false
		m.restartPending = "a newer dejima is installed on disk — restart dejima to apply it"
		return m, nil

	case gatewayOpenedMsg:
		return m.onGatewayOpened(msg), nil
	case importScopesMsg:
		return m.onImportScopes(msg), nil
	case importDoneMsg:
		return m.onImportDone(msg), nil
	case islandSecretsMsg:
		if v := m.secretsPane; v != nil && v.island == msg.island {
			v.loading = false
			if msg.err != nil {
				v.err = msg.err.Error()
			} else {
				v.err, v.secrets = "", msg.secrets
				// Clamp to rowCount, not len(secrets): the pane has a trailing
				// "add a secret" row at index len(secrets), so clamping to the
				// secrets alone would knock the cursor OFF that row on every
				// reload — including the reload that follows adding a secret.
				if v.cursor >= v.rowCount() { // a removal can shrink the list
					v.cursor = max(0, v.rowCount()-1)
				}
				if msg.added != "" {
					v.restartPending = true
					v.notice = "stored " + msg.added
				}
			}
		}
		return m, nil

	case restartDoneMsg:
		if v := m.restartPane; v != nil && v.island == msg.island {
			v.busy = false
			verb := "restarted"
			if msg.updated {
				verb = "updated"
			}
			switch {
			case len(msg.failed) > 0:
				v.notice = ""
				v.err = fmt.Sprintf("%d %s; failed: %s", msg.ok, verb, strings.Join(msg.failed, ", "))
				if msg.err != nil {
					v.err += " (" + msg.err.Error() + ")"
				}
			case len(msg.notRelaunched) > 0:
				// Installed but still running the old process. Not a success line:
				// the version on disk and the version in memory disagree, and only
				// a restart settles it.
				v.notice = ""
				v.err = fmt.Sprintf("%d updated, but %s did not relaunch — the NEW version is "+
					"installed and the OLD one is still running. Restart them with [⏎].",
					msg.ok, strings.Join(msg.notRelaunched, ", "))
			case msg.updated:
				v.err = ""
				v.notice = fmt.Sprintf("updated and relaunched %d agent(s) on the new version. [esc] to close.", msg.ok)
			default:
				v.err = ""
				v.notice = fmt.Sprintf("restarted %d agent(s) — new environment loaded. [esc] to close.", msg.ok)
			}
		}
		return m, nil

	case providerCredsMsg:
		if st := m.settings; st != nil && st.page == settingsProviders {
			if msg.err != nil {
				st.provErr = msg.err.Error()
			} else {
				st.provCreds, st.provCands, st.provErr = msg.creds, msg.cands, ""
			}
		}
		return m, nil

	case providerKeySavedMsg:
		if st := m.settings; st != nil && st.page == settingsProviders {
			st.provBusy = false
			if msg.err != nil {
				st.provErr, st.provNotice = msg.err.Error(), ""
				return m, nil
			}
			st.provCreds, st.provErr = msg.creds, ""
			st.provNotice = fmt.Sprintf("%s key saved — restart an agent to pick it up", msg.provider)
		}
		// Clear the stale key-gap the agent picker warns from, or it keeps saying
		// "needs an LLM key (none set)" about a key just stored. Refetching is the
		// authoritative version of what adderKeySetMsg does by hand.
		return m, m.fetchSetupReadinessCmd()

	case localStatusMsg:
		// The header's copy is updated whoever asked for the status and wherever
		// the settings overlay happens to be — this message is the ONLY place the
		// names change, so gating it on the sub-page being open is how the header
		// would come to show a model list from before the last pull.
		if msg.err == nil {
			m.localModels = pulledModelNames(msg.status)
		}
		// Land the status in the settings sub-page only if it's still open on it.
		if s := m.settings; s != nil && s.page == settingsLocal {
			if msg.err != nil {
				s.localErr, s.localActs = msg.err.Error(), nil
			} else {
				s.localStatus, s.localErr = msg.status, ""
				s.localActs = localActions(msg.status)
			}
			// What's offered changes with the status (an install removes its own
			// row), so a cursor left over from the previous list can point past
			// the end of this one.
			if s.sel >= len(s.localActs) {
				s.sel = 0
			}
		}
		return m, nil

	case localActionMsg:
		s := m.settings
		if s == nil || s.page != settingsLocal {
			return m, nil
		}
		if msg.err != nil {
			s.localNotice = styleErrored.Render("✗ " + msg.verb + " didn't finish: " + msg.err.Error())
		} else {
			s.localNotice = styleRunning.Render("✓ " + msg.verb + " finished")
		}
		// Re-ask the daemon rather than assuming: the status is what decides
		// which rows the page now offers, and the child may have half-succeeded.
		s.localStatus, s.localErr, s.localActs = nil, "", nil
		return m, m.fetchLocalStatusCmd()

	case latestReleaseMsg:
		if msg.latest != "" {
			m.latestRelease = msg.latest
			m.latestNotes = msg.notes
			m.latestURL = msg.url
			m.updateCheckErr = ""
			m.clientUpdate = selfupdate.Evaluate(version.Version, msg.latest, selfupdate.DetectMode()).UpdateAvailable
			m.daemonUpdate = daemonUpdateAvailable(msg.latest, m.overview)
		} else if msg.err != nil {
			// Remember WHY we don't know, so [U] can say "couldn't check"
			// instead of claiming the build is current.
			m.updateCheckErr = msg.err.Error()
		}
		return m, nil

	case clientUpdatedMsg:
		m.updating = "" // the in-progress banner gives way to the result
		if msg.err != nil {
			m.updateError = "client update failed: " + msg.err.Error()
			m.updateApplied, m.restartPending = "", ""
		} else {
			// The binary on disk is new, but THIS process is still the old one —
			// it only takes effect on relaunch. Orange + sticky until they do.
			m.clientUpdate = false
			m.updateError, m.updateApplied = "", ""
			m.restartPending = "client updated to " + msg.version + " — restart dejima to apply"
		}
		return m, nil

	case daemonUpdateVerifyMsg:
		m.updating = ""
		switch {
		case msg.err != nil:
			m.updateError = "daemon update: " + msg.err.Error() +
				" — check it with `dejima wsl status`, or `wsl -d <distro> -u root -- systemctl status dejimad`"
		case msg.want != "" && msg.version == msg.want:
			// It worked. The error we saw was the restart, which is what an
			// update is.
			m.daemonUpdate = false
			return m, m.showUpdateApplied("daemon updated to " + msg.version)
		default:
			// Back, but not on the new version: a genuine failure, and now it
			// can say so precisely instead of reporting a transport error.
			//
			// The new binary IS installed at this point — prepareDaemonUpdate ran
			// synchronously and only then did the daemon ack — so the remedy is to
			// restart the process, not to update again. Naming that matters
			// because "the update did not take" reads as "try again", and trying
			// again re-installs a binary that is already there.
			m.updateError = "daemon restarted but is still on " + msg.version +
				" — the new binary is installed, the restart did not take. " +
				daemonRestartRemedy(m.activeHost)
		}
		return m, nil

	case daemonUpdatedMsg:
		m.updating = "" // the in-progress banner gives way to the result
		switch {
		case msg.err != nil:
			// AN ERROR HERE IS NOT NECESSARILY A FAILURE, and treating it as one
			// reported "daemon update failed" for updates that had just
			// succeeded. The daemon installs the new binary and then RESTARTS
			// itself; on the WSL transport every connection is a wsl.exe + socat
			// subprocess, so the restart tears the tunnel down and the in-flight
			// response dies with it. The operator saw "dejimad unavailable" while
			// `dejimad --version` reported the new version.
			//
			// So verify by OUTCOME rather than by response: wait for the daemon
			// to come back and ask what version it is. That is the question
			// anyone actually has, and unlike the response it survives the
			// restart the update deliberately caused.
			m.updating = "daemon restarting — checking the new version…"
			return m, m.verifyDaemonUpdateCmd(m.latestRelease)
		case msg.resp != nil && msg.resp.Applying:
			// APPLYING IS NOT DONE. It means the new binary is installed and a
			// restart has been ASKED FOR — the daemon acks before restarting,
			// because the restart kills the process serving the response.
			//
			// Reporting that as success made the TUI announce "daemon updated to
			// v0.9.3 — restarting, reconnecting shortly" in green, after which the
			// banner came back reading "update available: daemon v0.8.96→v0.9.3".
			// The install HAD worked; the restart had not. On WSL there is often
			// no systemd to restart into, which restartFailureHint already knows
			// and says in the daemon log — where nobody was looking, because the
			// screen said it had worked.
			//
			// The failure branch below already verifies by OUTCOME: it waits for
			// the daemon and asks what version it is. That instrument existed and
			// was pointed only at the case that looked like failure. The case that
			// looks like success is the one that needs it.
			m.updating = "daemon restarting — checking the new version…"
			return m, m.verifyDaemonUpdateCmd(msg.resp.Latest)
		case msg.resp != nil && msg.resp.Deferred:
			// The restart would drop every attached terminal, so the daemon held
			// off. Re-prompt to force (the y/n confirm sets force=true), or let the
			// operator detach those terminals first and retry.
			n := msg.resp.AttachedClients
			m.confirm = &confirmPrompt{verb: "update-daemon", force: true}
			m.lastNotice = fmt.Sprintf("update deferred: %s, closing every open terminal — force anyway?", pluralizeTerminals(n))
		default:
			m.lastNotice = "daemon already up to date"
		}
		return m, nil

	case updateNoticeFadedMsg:
		// Only clear if this is still the banner that armed the fade — a newer
		// success set since then owns the slot and its own later fade.
		if msg.token == m.applyToken {
			m.updateApplied = ""
		}
		return m, nil

	case auditLoadedMsg:
		if m.audit != nil {
			m.audit.applyLoaded(msg)
		}
		return m, nil

	case grantsLoadedMsg:
		if m.grants != nil {
			m.grants.applyLoaded(msg)
		}
		return m, nil

	case hostGHActionMsg:
		if m.grants == nil {
			return m, nil
		}
		m.grants.applyHostGHAction(msg)
		if msg.err != nil {
			return m, nil
		}
		// Re-read from the daemon rather than assuming the mutation's shape —
		// the pane should show what IS, not what we asked for.
		return m, m.loadGrantsCmd(m.grants.island)

	case tokensLoadedMsg:
		if m.team != nil {
			m.team.applyLoaded(msg)
		}
		return m, nil

	case aggregateLoadedMsg:
		if m.aggregate != nil {
			m.aggregate.applyLoaded(msg)
		}
		return m, nil

	case tokenMintedMsg:
		if m.team != nil {
			m.team.minting = false
			if msg.err != nil {
				m.team.actionErr = msg.err.Error()
				// An encode failure still mints the token — reload so the orphaned
				// token shows in the list (and can be revoked) right away.
				if msg.resp != nil {
					m.team.loading = true
					return m, m.loadTokensCmd()
				}
			} else {
				m.team.minted = msg.resp
				m.team.mintedBlob = msg.blob
			}
		}
		return m, nil

	case clipboardCopiedMsg:
		// The OSC-52 escape was already written; surface the ✓ confirmation.
		m.lastNotice = msg.notice
		return m, nil

	case githubIdentitiesMsg:
		if m.github != nil {
			m.github.loading = false
			if msg.err != nil {
				m.github.err = msg.err.Error()
			} else {
				m.github.identities = msg.identities
				m.github.err = ""
			}
		}
		return m, nil

	case tokenRevokedMsg:
		if m.team != nil {
			if msg.err != nil {
				m.team.actionErr = "revoke: " + msg.err.Error()
				return m, nil
			}
			// Reload so the list reflects the revoke immediately.
			m.team.loading = true
			return m, m.loadTokensCmd()
		}
		return m, nil

	case scopesLoadedMsg:
		if m.scope != nil && m.scope.island == msg.island {
			m.scope.applyLoaded(msg)
		}
		return m, nil

	case scopeMutatedMsg:
		if m.scope != nil && m.scope.island == msg.island {
			m.scope.busy = false
			if msg.err != nil {
				m.scope.errText = msg.verb + ": " + msg.err.Error()
				return m, nil
			}
			// Reload so the list reflects the grant/revoke immediately.
			m.scope.loading = true
			return m, m.loadScopesCmd(msg.island)
		}
		return m, nil

	case resourcesUpdatedMsg:
		if m.resEditor != nil {
			m.resEditor.busy = false
		}
		if msg.err != nil {
			m.lastError = "resources: " + msg.err.Error()
		} else {
			m.resEditor = nil
			if msg.restartRequired {
				// OOM priority is create-time, so it only takes effect on a
				// container recreate — offer to do that now, for this island only.
				m.confirm = &confirmPrompt{verb: "recreate-island", island: msg.island}
			} else {
				m.lastNotice = "resources updated"
			}
		}
		return m, tea.Batch(m.fetchListCmd(), m.fetchDetailCmd(msg.island))

	case spawnGrantLoadedMsg:
		if m.spawnGrant != nil && m.spawnGrant.island == msg.island {
			m.spawnGrant.applyLoaded(msg)
		}
		return m, nil

	case spawnGrantMutatedMsg:
		if m.spawnGrant != nil && m.spawnGrant.island == msg.island {
			m.spawnGrant.busy = false
			if msg.err != nil {
				verb := "grant"
				if msg.revoked {
					verb = "revoke"
				}
				m.spawnGrant.actionErr = verb + ": " + msg.err.Error()
				return m, nil
			}
			// Reload so the overlay reflects the new granted/used state immediately.
			m.spawnGrant.loading = true
			m.lastNotice = "sub-agent budget updated"
			if msg.revoked {
				m.lastNotice = "sub-agent budget revoked"
			}
			return m, m.loadSpawnGrantCmd(msg.island)
		}
		return m, nil

	case modelEditorLoadedMsg:
		if m.modelEditor != nil && m.modelEditor.agentID == msg.agentID {
			if msg.err != nil {
				m.lastError = "load agent capabilities: " + msg.err.Error()
				m.modelEditor = nil
			} else {
				m.modelEditor.applyLoaded(msg)
			}
		}
		return m, nil

	case providerKeySetMsg:
		if ed := m.modelEditor; ed != nil {
			ed.busy = false
			if msg.err != nil {
				m.lastError = "set provider key: " + msg.err.Error()
			} else {
				ed.keySet, ed.keyInput = true, ""
				if ed.applyCfgAfterKey {
					// The save also changed provider/model — apply it, then that
					// message closes the editor (and prompts a recreate if needed).
					ed.applyCfgAfterKey, ed.busy = false, true
					return m, m.applyAgentConfigCmd(ed.island, ed.agentID, ed.currentProvider(), ed.model)
				}
				m.modelEditor = nil // key stored — close the pop-up
				m.lastNotice = "key set for " + msg.provider + " — applies to all " + msg.provider + " agents"
			}
		}
		return m, nil

	case agentConfiguredMsg:
		if m.modelEditor != nil {
			m.modelEditor.busy = false
		}
		if msg.err != nil {
			m.lastError = "agent config: " + msg.err.Error()
		} else {
			island := ""
			if m.modelEditor != nil {
				island = m.modelEditor.island
			}
			m.modelEditor = nil
			if msg.restartRequired {
				m.confirm = &confirmPrompt{verb: "recreate-island", island: island}
			} else {
				m.lastNotice = "agent model updated"
			}
			return m, tea.Batch(m.fetchListCmd(), m.fetchDetailCmd(island))
		}
		return m, nil

	case detailMsg:
		if msg.gen != m.gen {
			return m, nil // stale: belongs to a previous connection
		}
		if name := m.selectedName(); msg.info != nil && msg.info.Name == name {
			m.detail = msg.info
			m.events_ = msg.events
			// Surface a fresh Claude credential auto-seed once (a3 wanted a surprise
			// capture VISIBLE, not silent). It also renders in the island's Recent
			// feed below; this is the prominent one-time banner.
			if note, at, ok := claudeAutoSeedNotice(msg.events, m.seededNoticeAt, time.Now()); ok {
				m.lastNotice = note
				m.seededNoticeAt = at
			}
		}
		return m, nil

	case errMsg:
		if m.demo {
			return m, nil // demo never talks to a daemon; ignore stray fetch errors
		}
		if msg.err != nil {
			m.lastError = msg.err.Error()
			// A daemon that's gone unreachable: attach an actionable diagnosis
			// (computed here, not in the renderer, since the local path shells out).
			// Local → why dejimad on this machine is down + how to fix; remote → calm
			// recovery steps for a teammate/laptop pointed at a server (safe work,
			// auto-retry, tailnet check, reinstall, ask-operator).
			if isConnectionError(msg.err) {
				switch {
				case m.activeHost == "":
					d := diagnoseLocalDaemon()
					m.daemonHelp = &d
				case wsl.IsHost(m.activeHost):
					// A wsl:// target is a LOCAL tunnel through wsl.exe. Sending it
					// down the remote path told an operator to check the tailnet and
					// ask "the operator" about a server on their own machine, while
					// the one command that fixes it appeared on neither list.
					//
					// Paint the probe-free diagnosis NOW and refine it when the probe
					// lands: wsl.Probe shells out and can boot a stopped distro, so
					// running it here would freeze the dashboard for seconds. What is
					// painted first says only what is true without a probe.
					d := diagnoseWSLDaemon(wsl.Distro(m.activeHost), nil, errWSLProbePending)
					m.daemonHelp = &d
					return m, probeWSLDiagnosisCmd(m.activeHost)
				default:
					d := diagnoseRemoteDaemon(m.activeHost)
					m.daemonHelp = &d
				}
			}
		}
		return m, nil

	case wslDiagnosisMsg:
		// The refined answer. Dropped if the daemon came back while we were
		// probing — replacing a cleared panel would resurrect an error the
		// operator has already watched disappear.
		if m.daemonHelp != nil && msg.host == m.activeHost {
			d := msg.diagnosis
			m.daemonHelp = &d
		}
		return m, nil

	case opCompleteMsg:
		delete(m.dirtyOps, msg.name)
		if msg.err != nil {
			// A purge blocked by the unpushed-work guard ends with "...--force...".
			// Offer a force-purge confirmation instead of just surfacing the error,
			// so the operator can override from the TUI without dropping to the CLI.
			// Same shape for an agent removal the worktree guard refused: offer the
			// override in place rather than making the operator drop to the CLI.
			// Note it is armed with msg.agent, not the highlighted row — a list
			// refresh between the request and this reply could otherwise point the
			// override at a different agent than the one that was refused.
			if msg.verb == "remove-agent" && strings.Contains(msg.err.Error(), "--force") {
				m.lastError = msg.err.Error()
				m.confirm = &confirmPrompt{verb: "force-remove-agent", island: msg.name, agent: msg.agent}
				return m, nil
			}
			if msg.verb == "purge" && strings.Contains(msg.err.Error(), "--force") {
				m.lastError = msg.err.Error()
				m.confirm = &confirmPrompt{verb: "force-purge", island: msg.name}
				return m, tea.Batch(m.fetchListCmd(), m.fetchOverviewCmd())
			}
			m.lastError = fmt.Sprintf("%s %s: %v", msg.verb, msg.name, msg.err)
		} else if msg.notice != "" {
			m.lastNotice = msg.notice // e.g. "'build' was taken — named it build-2"
		}
		cmds := []tea.Cmd{m.fetchListCmd(), m.fetchOverviewCmd(), m.fetchPendingActionsCmd()}
		if m.approvals != nil {
			// Refresh the rules section too while the overlay's open (covers
			// approve+rule and revoke); skipped otherwise to avoid a needless GET.
			cmds = append(cmds, m.fetchPolicyCmd())
		}
		return m, tea.Batch(cmds...)

	case imageBuildDoneMsg:
		m.building = false
		if msg.err != nil {
			m.lastError = fmt.Sprintf("image build: %v", msg.err)
		} else {
			// Building the image changes nothing on its own — a running island stays on
			// the image it was created from. Name the second step, since that's the one
			// that actually moves an island onto what we just built. Action first, so
			// the narrow-terminal clip eats the parenthetical rather than the
			// instruction.
			m.imageBuiltPending = "image built — now: select an island, [s] → \"Upgrade to the image on the host\" (islands keep their old image until recreated)"
		}
		return m, m.fetchOverviewCmd()

	case reposDiscoveredMsg:
		if m.creator != nil {
			m.creator.onReposDiscovered(msg)
		}
		return m, nil

	case creatorKeySetMsg:
		if c := m.creator; c != nil {
			c.keyBusy = false
			if msg.err != nil {
				c.err = "save key: " + msg.err.Error()
			} else {
				if c.keySetOK == nil {
					c.keySetOK = map[string]bool{}
				}
				c.keySetOK[msg.provider] = true
				c.err, c.keyInput = "", ""
				c.step = stepAgents // key stored — continue to the roster
			}
		}
		return m, nil

	case adderKeySetMsg:
		if a := m.agentAdder; a != nil {
			a.keyBusy = false
			if msg.err != nil {
				a.err = "save key: " + msg.err.Error()
			} else {
				// The provider key now exists — clear the local gap so a second add
				// this session doesn't re-prompt, then continue to the label step.
				for t, provs := range m.agentProviders {
					for _, p := range provs {
						if p == msg.provider {
							delete(m.agentKeyGap, t)
						}
					}
				}
				a.keyGap = m.agentKeyGap
				a.err, a.keyInput = "", ""
				a.phase = adderLabel
			}
		}
		return m, nil

	case repoStatusMsg:
		if m.creator != nil {
			m.creator.onRepoStatus(msg)
		}
		return m, nil

	case ghIdentitiesMsg:
		if m.creator != nil {
			return m.onGhIdentities(msg)
		}
		return m, nil

	case ghReposMsg:
		if m.creator != nil {
			m.creator.onGhRepos(msg)
		}
		return m, nil

	case ghRepoCreatedMsg:
		if m.creator != nil {
			return m.onGhRepoCreated(msg)
		}
		return m, nil

	case agentAddedMsg:
		if m.agentAdder != nil {
			if msg.err != nil {
				m.agentAdder.adding = false
				m.agentAdder.err = msg.err.Error()
				return m, nil
			}
			m.agentAdder = nil
		}
		if msg.notice != "" {
			m.lastNotice = msg.notice // e.g. "'build' was taken — named it build-2"
		}
		m.expanded[msg.island] = true // reveal the island so the new agent shows
		// Launch the freshly-added agent in a new tab, leaving the dashboard up.
		// agentLabel is passed through because the list refresh below is async, so
		// m.islands doesn't yet carry the new agent for the title lookup.
		if canOpenNewWindow() {
			var err error
			if msg.attachable {
				err = m.openInNewWindow(msg.island, msg.agentID, msg.agentLabel)
			} else {
				err = m.openAgentLogsWindow(msg.island, msg.agentID, msg.agentLabel)
			}
			if err != nil {
				m.lastError = err.Error()
			}
		}
		return m, tea.Batch(m.fetchListCmd(), m.fetchOverviewCmd())

	case islandCreatedMsg:
		if m.creator != nil {
			if msg.err != nil {
				m.creator.creating = false
				if isGitHubIdentityGateError(msg.err) {
					// Upgrade the daemon's bare "needs a GitHub identity" refusal into
					// a guided connect step instead of a dead-end error (surface 2).
					m.creator.gateRepo = m.creator.resolution.Repo
					m.creator.step = stepGitHubGate
					m.creator.err = ""
				} else {
					m.creator.err = msg.err.Error()
				}
				return m, nil
			}
			m.creator = nil
			// A GATEWAY AGENT IS USELESS UNTIL ITS UI IS REACHABLE, so creating one
			// ends by opening it. Attaching would drop the operator at a headless
			// agent's logs and leave them to discover `agent open` on their own —
			// which is what happened.
			//
			// It goes through the same in-process forward as everything else, so the
			// tunnel outlives this moment and the browser tab keeps working.
			if port, isGW := m.gatewayPorts[msg.agentType]; isGW && port != 0 && m.tunnels != nil {
				m.lastNotice = "created " + msg.name + " — waiting for its gateway to start…"
				return m, tea.Batch(m.openGatewayCmd(msg.name, msg.agentID),
					m.fetchListCmd(), m.fetchOverviewCmd())
			}
			// Open the new island in a new tab so the dashboard stays up; fall back
			// to attaching in this terminal when there's no new-window backend.
			// Attach straight into the PRIMARY agent (by id) rather than the bare
			// island, so a multi-agent island doesn't dump a non-technical operator
			// onto the `connect` "Attach which? [1]" picker right after create.
			if canOpenNewWindow() {
				if err := m.openInNewWindow(msg.name, msg.agentID, msg.agentLabel); err != nil {
					m.lastError = err.Error()
				} else {
					m.lastNotice = "created " + msg.name + " — opened in a new tab"
				}
				return m, tea.Batch(m.fetchListCmd(), m.fetchOverviewCmd())
			}
			m.connectTo, m.connectAgent = msg.name, msg.agentID // drop straight into the primary agent
			return m, tea.Quit
		}
		return m, nil
	}
	return m, nil
}

func (m tuiModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// FIRST, before any binding can act on it: drop a byte that is a fragment of
	// an escape sequence a terminal failed to deliver atomically. On such a
	// terminal the up arrow arrives as esc, then "[", then "A" — and "A" opens
	// the audit ledger. See escseq.go. This is above the overlay dispatch on
	// purpose: every pane binds letters, so a guard inside one of them would
	// leave the rest exposed.
	mm, swallow := m.swallowEscapeSequenceByte(msg)
	m = mm
	if swallow {
		return m, nil
	}
	// A success notice lingers until the next keystroke, then clears (an action
	// may set a fresh one — e.g. setup-ssh sets it via runConfirmed below).
	m.lastNotice = ""
	// A confirmation modal is top-most: it owns keys whenever open, even over an
	// overlay that spawned it (e.g. approve / deny / approve-rule from the
	// approvals overlay). Otherwise that overlay's key handler swallows the typing
	// and the Enter, leaving the modal unusable.
	if m.confirm != nil {
		switch msg.String() {
		case "esc", "ctrl+[", "ctrl+c":
			m.confirm = nil
			return m, nil
		case "enter":
			c := *m.confirm
			m.confirm = nil
			return m.runConfirmed(c)
		case "backspace":
			if len(m.confirm.answer) > 0 {
				m.confirm.answer = m.confirm.answer[:len(m.confirm.answer)-1]
			}
			return m, nil
		default:
			// Read the RUNES, not the byte length of the formatted key string.
			// `len(msg.String()) == 1` is a byte test wearing a character test's
			// clothes: it drops every multi-byte rune, and on Windows it can
			// reject an ordinary keypress whose String() carries more than the
			// character itself — which is how a confirm that says "Type y then
			// press Enter" silently refuses to accept y. Same defect class as
			// e92f32c, in the one dialog where the alternative is being unable
			// to say yes to anything at all.
			if typed := pastableInput(msg); typed != "" {
				m.confirm.answer += typed
			}
			return m, nil
		}
	}
	// The new-island creator owns all keys while active.
	if m.creator != nil {
		return m.creatorKey(msg)
	}
	// The connection switcher owns all keys while open.
	if m.switcher != nil {
		return m.switcherKey(msg)
	}
	// The add-agent overlay owns keys while open.
	if m.agentAdder != nil {
		return m.agentAdderKey(msg)
	}
	// The Import pane owns keys while open.
	if m.importPane != nil {
		return m.importKey(msg)
	}
	// The Secrets pane owns keys while open.
	if m.secretsPane != nil {
		return m.secretsKey(msg)
	}
	// The restart checklist owns keys while open.
	if m.restartPane != nil {
		return m.restartKey(msg)
	}
	// The façade-setup pane owns keys while shown. Any dismissing key closes it;
	// nothing else is bound, so a stray keypress can't act on the island behind it.
	if m.sshHelp {
		switch msg.String() {
		case "esc", "ctrl+[", "q", "enter", "?":
			m.sshHelp = false
		}
		return m, nil
	}
	// The help overlay owns keys while shown.
	if m.help {
		switch msg.String() {
		case "?", "esc", "ctrl+[", "q":
			m.help = false
		case "a":
			m.helpMore = !m.helpMore // expand / collapse the reference dropdown
			m = m.scrollHelpLines(0) // re-clamp scroll to the new content height
		case "j", "down":
			m = m.scrollHelpLines(1)
		case "k", "up":
			m = m.scrollHelpLines(-1)
		case "pgdown", "ctrl+d", " ":
			m = m.scrollHelpLines(m.helpInnerHeight() - 1)
		case "pgup", "ctrl+u":
			m = m.scrollHelpLines(-(m.helpInnerHeight() - 1))
		case "g", "home":
			m.helpScroll = 0
		case "G", "end":
			m = m.scrollHelpLines(1 << 30)
		}
		return m, nil
	}
	// The per-row action menu owns keys while open.
	if m.menu != nil {
		return m.actionMenuKey(msg)
	}
	// The GitHub identity pane owns keys while open.
	if m.github != nil {
		return m.githubKey(msg)
	}
	// The settings overlay owns keys while open.
	if m.settings != nil {
		return m.settingsKey(msg)
	}
	// The per-island resources overlay owns keys while open.
	if m.resEditor != nil {
		return m.resEditorKey(msg)
	}
	// The per-island sub-agent-budget overlay owns keys while open.
	if m.spawnGrant != nil {
		return m.spawnGrantKey(msg)
	}
	// The per-agent model/provider/key overlay owns keys while open.
	if m.modelEditor != nil {
		return m.modelEditorKey(msg)
	}
	// The audit-ledger viewer owns keys while open.
	if m.audit != nil {
		return m.auditKey(msg)
	}
	// The island-grants trust view owns keys while open.
	if m.grants != nil {
		return m.grantsKey(msg)
	}
	// The Port scope-picker owns keys while open.
	if m.scope != nil {
		return m.scopeKey(msg)
	}
	// The action-gate approvals overlay owns keys while open.
	if m.approvals != nil {
		return m.approvalsKey(msg)
	}
	// The visual-identity editor owns keys while open.
	if m.identity != nil {
		return m.identityKey(msg)
	}
	// The Team / invite overlay owns keys while open.
	if m.team != nil {
		return m.teamKey(msg)
	}
	// The host-utilization panel owns keys while open.
	if m.aggregate != nil {
		return m.aggregateKey(msg)
	}
	// The host-terminal band owns keys while focused (expanded + driving). After
	// the confirm guard, so a band-opened "close terminal" confirm takes keys.
	if m.bandFocused {
		return m.bandKey(msg)
	}

	switch msg.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "?":
		m.help = true
		m.helpScroll = 0 // always open at the top (the title)
		return m, nil
	case "A":
		// Audit-ledger viewer (chain-verification + recent governance activity).
		return m.openAuditView()
	case "T":
		// Trust surface — what the highlighted island can reach (Port · MCP ·
		// links · capabilities). Agent rows inherit their island's grants.
		return m.openGrantsView(m.selectedName())
	case "$":
		// Per-island secrets. '$' for the shell-variable association — these are
		// environment variables to the tools that use them.
		return m.openSecretsView(m.selectedIslandName())
	case "V":
		// Action-gate approvals — the queue of cross-island actions awaiting a
		// decision (reView) + the active auto-approve rules. Refresh both on open.
		// (G is jump-to-bottom.)
		m.approvals = &approvalsView{}
		return m, tea.Batch(m.fetchPendingActionsCmd(), m.fetchPolicyCmd())
	case "I":
		// Team / Invite — owner-only: mint a teammate's token (role + scope), show
		// the copyable invite, list + revoke issued tokens. The list call gates the
		// view to owners (a non-owner caller 403s → an explanatory panel).
		return m.openTeamView()
	case "#":
		// Toggle bare agent ids on/off live (names-only by default). The same
		// reveal the --ids flag / DEJIMA_SHOW_IDS set at launch; every agent render
		// resolves through agentDisplay, so flipping showIDs re-labels on next draw.
		showIDs = !showIDs
		if showIDs {
			m.lastNotice = "showing agent ids (name (id)) — press # to hide"
		} else {
			m.lastNotice = "names only — press # to reveal ids"
		}
		return m, nil
	case "!":
		// Demo-only: stage/unstage the action-gate scene (pending actions + badge)
		// so the hero fleet shot stays clean until you want the approval clip.
		if m.demo {
			m.demoApprovals = !m.demoApprovals
			return m, m.fetchPendingActionsCmd()
		}
	case "P":
		// Port scope-picker for the selected island (brokered host-file grants).
		// Capital P; lowercase p is group-by-repo.
		if name := m.selectedName(); name != "" {
			return m.openScopeView(name)
		}
		return m, nil
	case "n":
		return m.openCreator()
	case "L":
		// Only on the empty first-run screen, and only while the credential is
		// actually missing — the same condition that renders the offer. A key
		// that does something on one screen and nothing on another is worse than
		// no key, so this stays tied to the text advertising it.
		if len(m.islands) == 0 && m.setupChecked && !m.claudeSeeded {
			if !canOpenNewWindow() {
				m.lastNotice = "can't open a window here — press r after setting Claude up on this machine"
				return m, nil
			}
			if err := m.openAuthPushWindow(); err != nil {
				m.lastError = "couldn't open a window for the Claude setup"
				return m, nil
			}
			m.lastNotice = "opened `dejima auth push` — it copies this machine's Claude login to the server"
			return m, nil
		}
	case "/", "`":
		// Toggle + focus the pinned host-terminal band (above the island list).
		// `/` is the primary key; backtick kept as an alias.
		if m.hostTerminalsAvailable() {
			m.bandExpanded = true
			m.bandFocused = true
			if m.bandSel >= m.bandRowCount() {
				m.bandSel = 0
			}
		} else {
			// Say why the key's a no-op rather than leaving the operator guessing.
			// (On by default now; this only shows when the daemon disabled it.)
			m.lastNotice = hostTerminalsOffNote
		}
		return m, nil
	case "t":
		// New host terminal (uncontained shell on the daemon host) + attach.
		if m.hostTerminalsAvailable() {
			return m, m.createTerminalCmd("")
		}
		m.lastNotice = hostTerminalsOffNote
		return m, nil
	case "s":
		// Contextual settings. On an island/agent row `s` opens that row's settings
		// menu (which carries a "Dejima settings" nav button, and — for agents — an
		// "Island settings" one); anywhere else it drops straight into the global
		// Dejima settings. This subsumes the old `m` per-row action menu.
		if r := m.currentRow(); r.kind == rowIsland || r.kind == rowAgent {
			if mm, ok := m.openActionMenu(); ok {
				return mm, nil
			}
		}
		return m.openSettings(), nil
	case "S", ",":
		// Direct shortcuts to the global Dejima settings, regardless of the
		// highlighted row (power-user accelerators; `s` on a plain row does the same).
		return m.openSettings(), nil
	case switchKey:
		// Switch which server the dashboard is attached to. The header advertises
		// this key next to the server it names, which is where you notice you are
		// on the wrong one; it also stays reachable at Settings → Connection
		// target. `s` used to do this and now opens the highlighted row's menu —
		// the header went on saying "[s] switch" long after it stopped switching.
		return m.openSwitcher()
	case ">":
		// In-island /workspace shell for the selected island. (Enter opens the
		// island's agents; `>` — a shell prompt — opens the contained shell.)
		name := m.selectedName()
		if name == "" {
			return m, nil
		}
		if m.detail != nil && m.detail.Container != "running" {
			m.lastError = fmt.Sprintf("island %q is %s; `w` to wake it first", name, m.detail.Container)
			return m, nil
		}
		return m.openIslandShell(name)
	case "j", "down":
		if m.selected < m.rowCount()-1 {
			m.selected++
			m.detailScroll = 0
			return m, m.fetchDetailCmd(m.selectedName())
		}
	case "k", "up":
		if m.selected > 0 {
			m.selected--
			m.detailScroll = 0
			return m, m.fetchDetailCmd(m.selectedName())
		}
	case "g", "home":
		m.selected = 0
		m.detailScroll = 0
		return m, m.fetchDetailCmd(m.selectedName())
	case "G", "end":
		m.selected = m.rowCount() - 1
		m.detailScroll = 0
		return m, m.fetchDetailCmd(m.selectedName())
	case "pgdown", "ctrl+d":
		return m.scrollDetail(1), nil
	case "pgup", "ctrl+u":
		return m.scrollDetail(-1), nil
	case "enter", "o":
		// ⏎ opens the highlighted row — the primary, frequent action. For an
		// island/agent that means its session in a new TAB (tmux window / Windows
		// Terminal tab / a new terminal), keeping this dashboard up; for an
		// affordance row it runs the creator / add-agent flow. The per-row action
		// menu lives on `m`, not here, so opening never costs an extra keystroke.
		return m.activateRow()
	case "c":
		// Open the island's repo in VS Code / Cursor over Remote-SSH, straight at
		// /workspace — no folder-browsing. Needs the SSH façade (so the dejima-<island>
		// host exists) and a local editor CLI.
		if name := m.selectedName(); name != "" {
			if m.overview == nil || m.overview.SSHAddr == "" {
				// Same prerequisite as the gateway UI, so the same full guidance —
				// and the old one-liner pointed at "m → SSH setup", which the menu
				// does not build until the façade is already on.
				m.sshHelp = true
				return m, nil
			}
			if err := openInEditor("dejima-"+name, m.editor); err != nil {
				m.lastError = err.Error()
			} else {
				m.lastNotice = "opening " + name + " in your editor at /workspace…"
			}
		}
		return m, nil
	case " ", "right", "left":
		// Expand/collapse an island to reveal its agents + the add-agent row.
		if r := m.currentRow(); r.kind == rowIsland {
			switch msg.String() {
			case "right":
				m.expanded[r.island] = true
			case "left":
				m.expanded[r.island] = false
			default:
				m.expanded[r.island] = !m.islandExpandedByName(r.island)
			}
		}
		return m, nil
	case "E":
		// Expand/collapse all islands at once. Flips on the current state: if
		// every island is already expanded, collapse them all; otherwise expand.
		expand := !m.allIslandsExpanded()
		for _, isl := range m.islands {
			m.expanded[isl.Name] = expand
		}
		return m, nil
	case "p":
		// Toggle grouping the island list by repo (sibling/project view). Also
		// reachable from Settings; kept as a power-user accelerator.
		return m.toggleGrouped(), nil
	case "%":
		// Host-utilization panel — the privacy-preserving aggregate (counts +
		// total mem/cpu/disk, no names). Multi-tenant P4; readable by any caller.
		return m.openAggregateView()
	case "O":
		// Ownership lens (multi-tenant): flip the host-owner's view between your
		// islands (default) and every island on the daemon. Owner-only — a teammate's
		// list is already owner-filtered server-side (P2), so there's nothing to
		// toggle; say so rather than silently no-op. Also inert on a daemon that
		// predates the ownership model (no caller identity reported).
		switch {
		case m.callerOwner == "":
			m.lastNotice = "owner filtering activates once the daemon reports island ownership"
			return m, nil
		case m.callerRole != "owner":
			m.lastNotice = "you already see only your own islands"
			return m, nil
		}
		mm := m.toggleOwnerLens()
		if mm.ownerLens == lensAll {
			mm.lastNotice = "showing ALL islands on this daemon"
		} else {
			mm.lastNotice = "showing your islands only"
		}
		return mm, nil
	case "a":
		// Explicit "attach in this terminal" — replaces the dashboard. Useful
		// when the user actually wants the old behavior even though a
		// new-window backend is available.
		if r := m.currentRow(); (r.kind == rowIsland || r.kind == rowAgent) && m.detail != nil && m.detail.Container == "running" {
			if m.isHeadlessAgent(r.island, r.agentID) {
				m.lastError = "headless agent — press ⏎ to view its logs"
				return m, nil
			}
			m.connectTo, m.connectAgent = r.island, r.agentID
			return m, tea.Quit
		}
	case "+":
		// Add an agent to the current island (pick type; headless prompts a cmd).
		if r := m.currentRow(); r.island != "" {
			return m.openAgentAdder(r.island)
		}
	case "x", "X":
		// Remove the selected agent (agent rows only). Both cases, so pressing
		// the accelerator shown in the [s] menu ("x") works and the old uppercase
		// binding keeps working. An island may have zero agents — you can still
		// shell into it. The daemon enforces the one exception (a headless first
		// agent that is the container's PID 1) and surfaces it as an error here.
		if r := m.currentRow(); r.kind == rowAgent {
			m.confirm = &confirmPrompt{verb: "remove-agent", island: r.island, answer: "", agent: r.agentID}
		}
	case "[", "]":
		// Reorder the highlighted agent within its island (cosmetic). `[` moves it
		// up/earlier, `]` down/later; the cursor follows the agent.
		r := m.currentRow()
		if r.kind != rowAgent {
			return m, nil
		}
		isl, ok := m.islandByName(r.island)
		if !ok {
			return m, nil
		}
		idx := -1
		for i, a := range isl.Agents {
			if a.ID == r.agentID {
				idx = i
				break
			}
		}
		delta := -1
		if msg.String() == "]" {
			delta = 1
		}
		// No-op at the ends.
		if idx < 0 || (delta < 0 && idx == 0) || (delta > 0 && idx == len(isl.Agents)-1) {
			return m, nil
		}
		m.selected += delta // agent rows are contiguous + in order, so the cursor follows
		return m, m.moveAgentCmd(r.island, r.agentID, delta)
	case "e":
		// Rename: island rows set a cosmetic display title; agent rows relabel.
		// Both are cosmetic — the island Name slug and the agent id are unchanged.
		switch r := m.currentRow(); r.kind {
		case rowAgent:
			cur := ""
			if isl, ok := m.islandByName(r.island); ok {
				cur = agentByID(isl, r.agentID).Label
			}
			m.confirm = &confirmPrompt{verb: "relabel-agent", island: r.island, agent: r.agentID, answer: cur}
		case rowIsland:
			cur := ""
			if isl, ok := m.islandByName(r.island); ok {
				cur = isl.Title
			}
			m.confirm = &confirmPrompt{verb: "rename-island", island: r.island, answer: cur}
		}
	case "v":
		// Configure the agent's LLM provider/model + key (key-requiring types).
		if r := m.currentRow(); r.kind == rowIsland || r.kind == rowAgent {
			return m.openModelEditor(r.island, r.agentID)
		}
	case "h":
		if name := m.selectedName(); name != "" {
			m.dirtyOps[name] = "hibernating"
			return m, m.opCmd(name, "hibernate")
		}
	case "w":
		// The daemon-help panel only renders when there are NO islands (see
		// renderList), so there is nothing for "wake" to act on while it's up —
		// which makes `w` free to mean the thing the panel is actually offering.
		// Windows can't host dejimad, so the local target's only real fix is a
		// host in WSL2; turn that from a command to retype into a keystroke.
		if m.daemonHelp != nil && offerWSLSetup(*m.daemonHelp, wsl.Supported()) {
			if err := m.openWSLSetupWindow(); err != nil {
				m.lastError = err.Error()
			} else {
				m.lastNotice = "opened `dejima wsl setup` in a new window — the dashboard stays here"
			}
			return m, nil
		}
		if name := m.selectedName(); name != "" {
			m.dirtyOps[name] = "waking"
			return m, m.opCmd(name, "wake")
		}
	case "r":
		if name := m.selectedName(); name != "" {
			m.confirm = &confirmPrompt{verb: "reset", island: name}
		}
	case "u", "U":
		// Update Dejima: the client first (this local binary), then the daemon if the
		// client is already current and the daemon is behind. The daemon update goes
		// through the explicit "this RESTARTS the daemon and closes all terminals
		// fleet-wide" confirm + the defer-while-attached gate (see the update-daemon
		// verb) — so it's a consented action, not a silent side effect, and clients
		// reconnect through the restart. Also reachable deliberately via [H]. (Old
		// lowercase-u = island-upgrade moved into the [s] settings menu.)
		m.updateError = "" // clear a prior failure when retrying
		if m.clientUpdate {
			m.confirm = &confirmPrompt{verb: "update-client"}
		} else if m.daemonUpdate {
			m.confirm = &confirmPrompt{verb: "update-daemon"}
		} else if m.updateCheckErr != "" {
			// We never learned what the latest release is, so "up to date" would
			// be a claim we can't support.
			m.updateError = "couldn't check for updates: " + m.updateCheckErr
		} else {
			m.lastNotice = "already up to date"
		}
		return m, nil
	case "b":
		if !m.building {
			m.confirm = &confirmPrompt{verb: "build-image"}
		}
	case "d":
		if name := m.selectedName(); name != "" {
			m.confirm = &confirmPrompt{verb: "purge", island: name}
		}
	case "H":
		// Server menu — host/daemon controls (update daemon, SSH setup, build image,
		// refresh). A discoverable surface mirroring the per-row [s] settings menu; the
		// direct keys (/, b, R) still work. The daemon self-update lives ONLY here,
		// behind an explicit fleet-wide-restart warning.
		return m.openServerMenu(), nil
	case "esc", "ctrl+[":
		// Dismiss whichever sticky banner is showing (no overlay here): a failure, an
		// applied-but-needs-restart notice, or a built-image-needs-upgrade notice.
		// (Green fades itself.)
		m.updateError = ""
		m.restartPending = ""
		m.imageBuiltPending = ""
		return m, nil
	case "R":
		return m, tea.Batch(m.fetchListCmd(), m.fetchOverviewCmd(), fetchLatestReleaseCmd())
	}
	return m, nil
}

func (m tuiModel) runConfirmed(c confirmPrompt) (tea.Model, tea.Cmd) {
	switch c.verb {
	case "reset":
		// Typing the island name, like purge. Reset destroys the shared home volume
		// — every agent's conversation history and every tool login in the island,
		// irreversibly — and it sits one shift-key from [R] refresh and one letter
		// from the restart people actually want. `remove-secret` is strictly less
		// destructive and already asks you to type a name; this should not be the
		// cheaper keystroke of the two.
		if strings.TrimSpace(c.answer) == c.island {
			m.dirtyOps[c.island] = "resetting"
			return m, m.opCmd(c.island, "reset")
		}
	case "restart-agent", "restart-agent-cold":
		// Relaunch one agent's process so it picks up a new environment (a secret, a
		// model change). --resume keeps the conversation; cold doesn't. Gated on "y"
		// normally, and on the agent id when it looks mid-task — see confirmPrompt.strict.
		ok := strings.ToLower(strings.TrimSpace(c.answer)) == "y"
		if c.strict {
			ok = strings.TrimSpace(c.answer) == c.agent
		}
		if ok {
			m.dirtyOps[c.island] = "restarting agent"
			return m, m.restartAgentCmd(c.island, c.agent, c.verb == "restart-agent")
		}
	case "upgrade":
		if strings.ToLower(strings.TrimSpace(c.answer)) == "y" {
			m.dirtyOps[c.island] = "upgrading"
			return m, m.opCmd(c.island, "upgrade")
		}
	case "recreate-island":
		// Recreate the container so a create-time setting (OOM priority) applies.
		// Same mechanism as upgrade (recreate on the current image; workspace and
		// agent state preserved) — just a different prompt.
		if strings.ToLower(strings.TrimSpace(c.answer)) == "y" {
			m.dirtyOps[c.island] = "restarting"
			return m, m.opCmd(c.island, "upgrade")
		}
	case "build-image":
		if strings.ToLower(strings.TrimSpace(c.answer)) == "y" {
			m.building = true
			// renderFooterLeft early-returns on lastError before it ever reaches the
			// building case, and lastError is sticky until [esc] — so a stale error
			// from some earlier op would silently swallow the footer's ⏳ for the whole
			// build. Starting a build is a clean slate; drop it.
			m.lastError = ""
			m.imageBuiltPending = ""
			return m, m.buildImageCmd()
		}
	case "purge":
		if strings.TrimSpace(c.answer) == c.island {
			m.dirtyOps[c.island] = "purging"
			return m, m.opCmd(c.island, "purge")
		}
	case "force-purge":
		// The island name, not "y" — the escalated verb must not be the cheaper
		// one. Plain purge already types the name; force-purge is purge PLUS
		// overriding the guard, and it is offered at the exact moment the daemon
		// has PROVEN there is unpushed or uncommitted work to lose. That is when a
		// confirmation is most worth asking, not least. The operator has typed the
		// name once already, which makes this the cheapest possible ask and the
		// best-justified one in the app.
		if strings.TrimSpace(c.answer) == c.island {
			m.lastError = ""
			m.dirtyOps[c.island] = "purging"
			return m, m.opCmd(c.island, "purge-force")
		}
	case "remove-agent":
		// Require typing the agent id (parity with island purge typing the name) —
		// a destructive op shouldn't go through on a single keystroke.
		if strings.TrimSpace(c.answer) == c.agent {
			m.dirtyOps[c.island] = "removing agent"
			return m, m.removeAgentCmd(c.island, c.agent, false)
		}
	case "force-remove-agent":
		// The override after the worktree guard refused. It types the agent id
		// AGAIN rather than dropping to "y", because the escalated variant must not
		// be the cheaper one: force-purge made exactly that mistake until finding B
		// of the same sweep (plain purge typed the island name while forcing it
		// took one key), and this is the same moment — the daemon has just PROVEN
		// there is work to lose, which is when a confirmation is most worth asking,
		// not least.
		if strings.TrimSpace(c.answer) == c.agent {
			m.lastError = ""
			m.dirtyOps[c.island] = "removing agent"
			return m, m.removeAgentCmd(c.island, c.agent, true)
		}
	case "remove-secret":
		// Typing the NAME, like purge types the island name — removing a secret
		// breaks whatever tool was using it, so it shouldn't ride on one key.
		if strings.TrimSpace(c.answer) == c.agent {
			if v := m.secretsPane; v != nil {
				v.restartPending = true
			}
			return m, m.removeSecretCmd(c.island, c.agent)
		}
	case "remove-terminal":
		if strings.ToLower(strings.TrimSpace(c.answer)) == "y" {
			return m, m.removeTerminalCmd(c.agent) // c.agent carries the terminal id
		}
	case "approve-action":
		// The action id, not "y". The comment here used to say "require a typed
		// 'y' so it can't be rubber-stamped" over a gate that a single keystroke
		// satisfied — a containment claim in a source file that the code didn't
		// support. Resolved toward the comment, because this is the only verb in
		// the app that EXECUTES something on another island, and `remove-secret`
		// (far less consequential) already asks for a typed name.
		// (c.agent carries the action id.)
		if strings.TrimSpace(c.answer) == c.agent {
			return m, m.approveActionCmd(c.agent)
		}
	case "deny-action":
		// The typed text is an optional ledger reason (blank is fine); deny always
		// proceeds. (c.agent carries the action id.)
		return m, m.denyActionCmd(c.agent, strings.TrimSpace(c.answer))
	case "approve-rule":
		// Approve + add a scoped auto-approve rule. The typed answer is
		// "<max> [<ttl>]" (e.g. "20 1h"); blank max = unlimited, blank ttl = no
		// expiry. Look the action up by id so a queue refresh can't misdirect it.
		if a, ok := m.findPendingAction(c.agent); ok {
			maxCount, ttl := parseRuleSpec(c.answer)
			return m, m.approveRuleCmd(a, maxCount, ttl)
		}
	case "open-all-agents":
		// Confirmed opening many agent windows at once (Enter on a big island).
		if strings.ToLower(strings.TrimSpace(c.answer)) == "y" {
			return m.openAgents(c.island, m.attachableAgentIDs(c.island))
		}
	case "relabel-agent":
		// The typed text is the new label (blank clears it); no y/n gate.
		m.dirtyOps[c.island] = "renaming agent"
		return m, m.relabelAgentCmd(c.island, c.agent, strings.TrimSpace(c.answer))
	case "rename-island":
		// The typed text is the new display title (blank resets to the name).
		m.dirtyOps[c.island] = "renaming"
		return m, m.setIslandTitleCmd(c.island, strings.TrimSpace(c.answer))
	case "setup-ssh":
		if strings.ToLower(strings.TrimSpace(c.answer)) == "y" {
			return m.setupAccountSSH()
		}
	case "update-client":
		if strings.ToLower(strings.TrimSpace(c.answer)) == "y" {
			m.updating = "downloading the client update…"
			m.updateError = ""
			return m, applyClientUpdateCmd(m.latestRelease)
		}
	case "update-daemon":
		if strings.ToLower(strings.TrimSpace(c.answer)) == "y" {
			// A source-install daemon rebuilds (git pull + make install) before it
			// restarts — tens of seconds. Show progress so it doesn't look frozen.
			m.updating = "updating the daemon (building + installing, then restarting)…"
			m.updateError = ""
			return m, m.updateDaemonCmd(c.force)
		}
	}
	// Nothing above acted, which means the typed answer didn't satisfy the gate.
	// Say so. A confirmation that silently closes is indistinguishable from one
	// that worked — which is exactly how "delete does nothing, no error" went
	// unexplained: the operation was never attempted and nothing said why.
	if want := confirmExpectation(c); want != "" {
		typed := strings.TrimSpace(c.answer)
		if typed == "" {
			m.lastError = fmt.Sprintf("%s cancelled — %s", c.verb, want)
		} else {
			m.lastError = fmt.Sprintf("%s not confirmed — %s (you typed %q)", c.verb, want, typed)
		}
	}
	return m, nil
}

// confirmExpectation describes what a typed confirmation needed, for the
// message shown when it didn't match. Mirrors the gates in runConfirmed —
// a verb missing here degrades to silence, so keep the two together.
func confirmExpectation(c confirmPrompt) string {
	switch c.verb {
	case "purge", "reset", "force-purge":
		return fmt.Sprintf("type the island name %q exactly", c.island)
	case "remove-agent", "force-remove-agent":
		return fmt.Sprintf("type the agent id %q exactly", c.agent)
	case "remove-secret":
		return fmt.Sprintf("type the secret name %q exactly", c.agent)
	case "approve-action":
		return fmt.Sprintf("type the action id %q exactly", c.agent)
	case "restart-agent", "restart-agent-cold":
		if c.strict {
			return fmt.Sprintf("type the agent id %q exactly — it looks mid-task", c.agent)
		}
		return `type "y" to confirm`
	case "upgrade", "recreate-island", "build-image",
		"remove-terminal", "open-all-agents", "setup-ssh",
		"update-client", "update-daemon":
		return `type "y" to confirm`
	}
	// relabel-agent / rename-island / deny-action always act; approve-rule
	// depends on the action still being pending, not on the typed text.
	return ""
}

// setupAccountSSH authorizes this machine's default SSH key fleet-wide and
// writes a ~/.ssh/config entry for every island, so VS Code / Cursor can connect
// to any island with no further setup. Local, fast operations; on success a
// notice shows the result, on failure lastError explains. (No stdout — the
// shared CLI helpers' print-free cores are used.)
func (m tuiModel) setupAccountSSH() (tea.Model, tea.Cmd) {
	pub, err := defaultPublicKey()
	if err != nil {
		m.lastError = err.Error()
		return m, nil
	}
	line, err := os.ReadFile(pub)
	if err != nil {
		m.lastError = "read " + pub + ": " + err.Error()
		return m, nil
	}
	// Enroll via the daemon API (not a local file write): the daemon owns the
	// authorized_keys file, so this works whether the daemon is local or remote
	// and avoids the user-vs-root ~/.dejima ownership snag on a system service.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := m.client.AuthorizeAccountKey(ctx, strings.TrimSpace(string(line))); err != nil {
		m.lastError = "enroll device key: " + err.Error()
		return m, nil
	}
	host, port, err := endpointFromAddr(m.overview.SSHAddr, m.client.DaemonHost())
	if err != nil {
		m.lastError = err.Error()
		return m, nil
	}
	for _, isl := range m.islands {
		if _, _, werr := writeSSHConfigEntry(isl.Name, sshConfigBlock(isl.Name, host, port)); werr != nil {
			m.lastError = "write ssh config: " + werr.Error()
			return m, nil
		}
	}
	m.lastError = ""
	m.lastNotice = fmt.Sprintf("ssh ready — key authorized for all islands; %d ~/.ssh/config entr%s written. VS Code/Cursor: Remote-SSH → dejima-<island>",
		len(m.islands), pluralY(len(m.islands)))
	return m, nil
}

func pluralY(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}

// pluralizeTerminals renders an attached-terminal count for the deferred-update
// notice, e.g. "1 terminal attached" / "3 terminals attached".
func pluralizeTerminals(n int) string {
	if n == 1 {
		return "1 terminal attached"
	}
	return fmt.Sprintf("%d terminals attached", n)
}

// setIslandTitleCmd sets an island's cosmetic display title (blank resets it).
func (m tuiModel) setIslandTitleCmd(name, title string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := m.client.SetIslandTitle(ctx, name, title)
		return opCompleteMsg{name: name, verb: "rename-island", err: err}
	}
}

// relabelAgentCmd renames (relabels) an agent. An empty label clears it.
func (m tuiModel) relabelAgentCmd(name, agentID, label string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		ag, err := m.client.RelabelAgent(ctx, name, agentID, label)
		notice := ""
		if err == nil && ag != nil {
			notice = renameNotice(label, ag.Label) // daemon auto-increments collisions
		}
		return opCompleteMsg{name: name, verb: "relabel-agent", err: err, notice: notice}
	}
}

// removeAgentCmd removes an agent from an island. force skips the daemon's
// worktree guard, which refuses when the agent has uncommitted work.
func (m tuiModel) removeAgentCmd(name, agentID string, force bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		err := m.client.RemoveAgent(ctx, name, agentID, force)
		return opCompleteMsg{name: name, verb: "remove-agent", err: err, agent: agentID}
	}
}

// moveAgentCmd reorders an agent within its island by delta positions.
func (m tuiModel) moveAgentCmd(name, agentID string, delta int) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := m.client.MoveAgent(ctx, name, agentID, delta)
		return opCompleteMsg{name: name, verb: "reorder agent", err: err}
	}
}

// buildImageCmd rebuilds the island image from the daemon's embedded build
// context. Output is discarded — the footer shows an in-flight indicator and
// the CLI (`dejima image build`) is the place to watch full build logs.
func (m tuiModel) buildImageCmd() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		// See tui_create.go: the tail is what makes a failure actionable.
		tail := newBuildTail(40)
		if err := m.client.BuildImage(ctx, tail); err != nil {
			if out := tail.String(); out != "" {
				return imageBuildDoneMsg{err: fmt.Errorf("%w\n\n%s", err, out)}
			}
			return imageBuildDoneMsg{err: err}
		}
		return imageBuildDoneMsg{}
	}
}

func (m tuiModel) opCmd(name, verb string) tea.Cmd {
	return func() tea.Msg {
		// Upgrade stops, removes, and recreates the container; give it longer
		// than the quick start/stop verbs.
		timeout := 30 * time.Second
		if verb == "upgrade" {
			timeout = 2 * time.Minute
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		var err error
		switch verb {
		case "hibernate":
			_, err = m.client.HibernateIsland(ctx, name)
		case "wake":
			_, err = m.client.WakeIsland(ctx, name)
		case "reset":
			_, err = m.client.ResetIsland(ctx, name)
		case "upgrade":
			_, err = m.client.UpgradeIsland(ctx, name)
		case "purge":
			err = m.client.DeleteIsland(ctx, name, false)
		case "purge-force":
			err = m.client.DeleteIsland(ctx, name, true)
		}
		return opCompleteMsg{name: name, verb: verb, err: err}
	}
}

// rowKind tags each visible line in the island→agent tree.
type rowKind int

const (
	rowIsland      rowKind = iota // an island header (also the primary, when collapsed)
	rowAgent                      // an agent under an expanded island
	rowAddAgent                   // the "+ add agent" affordance under an expanded island
	rowSecrets                    // the island's secrets line, below its agents
	rowNewIsland                  // the trailing "+ new island" affordance
	rowTerminal                   // a host terminal (uncontained shell) in the Host section
	rowNewTerminal                // the "+ new terminal" affordance
)

// treeRow is one visible line in the list.
type treeRow struct {
	kind    rowKind
	island  string
	agentID string
	// depth nests agent-spawned sub-agents under their spawner: 0 = a top-level
	// agent, 1+ = a sub-agent indented beneath its parent. Only meaningful for
	// rowAgent.
	depth int
}

// hostTerminalsEnabled reports whether the daemon offers host terminals.
// Driven by the overview capability. Prefer hostTerminalsAvailable at UI/poll
// sites — this bare flag ignores the caller's role.
func (m tuiModel) hostTerminalsEnabled() bool {
	return m.overview != nil && m.overview.HostTerminalsEnabled
}

// hostTerminalsAvailable reports whether host terminals are usable by THIS
// caller: the daemon offers them AND the caller isn't a non-owner. Host
// terminals are uncontained host shells — an owner-only surface (GET/POST
// /v1/terminals is capOwner in roleauth) — so an operator/viewer must not poll,
// render, or try to open them: each call 403s "requires owner", and a passive
// poll flashes an error the teammate can't act on. We exclude the known
// non-owner roles (rather than requiring role=="owner") so an owner is never
// hidden if the daemon didn't stamp a role. The caller's role rides in on the
// same overview response that sets HostTerminalsEnabled, so it's known whenever
// this can be true.
func (m tuiModel) hostTerminalsAvailable() bool {
	return m.hostTerminalsEnabled() && m.callerRole != "operator" && m.callerRole != "viewer"
}

// hostTerminalsOffNote explains the `/` and `t` no-op when the daemon has host
// terminals disabled. On by default, so this is the explicit-opt-out case. Kept
// short so it isn't truncated in the footer's status strip.
const hostTerminalsOffNote = "host terminals are disabled on this daemon (--host-terminals=false)"

// islandExpanded reports whether an island's agents are revealed. Multi-agent
// islands default to expanded. Either can be toggled (space / ←/→), or all at
// once (E), which is remembered in m.expanded.
func (m tuiModel) islandExpanded(isl api.IslandInfo) bool {
	if v, ok := m.expanded[isl.Name]; ok {
		return v
	}
	return true
}

// allIslandsExpanded reports whether every island is currently expanded — used
// to flip the expand/collapse-all action and its footer label.
func (m tuiModel) allIslandsExpanded() bool {
	for _, isl := range m.islands {
		if !m.islandExpanded(isl) {
			return false
		}
	}
	return true
}

func (m tuiModel) islandExpandedByName(name string) bool {
	if isl, ok := m.islandByName(name); ok {
		return m.islandExpanded(isl)
	}
	return false
}

// visibleRows flattens the sorted islands into the navigable row list: each
// island header, its agents + an add-agent row when expanded, and one trailing
// new-island row.
func (m tuiModel) visibleRows() []treeRow {
	rows := make([]treeRow, 0, len(m.islands)+1)
	for _, isl := range m.orderedIslands() {
		rows = append(rows, treeRow{kind: rowIsland, island: isl.Name})
		if m.islandExpanded(isl) {
			ordered, depth := orderedAgents(isl.Agents)
			for i, a := range ordered {
				rows = append(rows, treeRow{kind: rowAgent, island: isl.Name, agentID: a.ID, depth: depth[i]})
			}
			rows = append(rows, treeRow{kind: rowAddAgent, island: isl.Name})
			// Secrets sit BELOW the agents: they're island-scoped configuration,
			// not another thing that runs. Always present, so an operator learns
			// the feature exists without having to go looking for a keybinding.
			rows = append(rows, treeRow{kind: rowSecrets, island: isl.Name})
		}
	}
	rows = append(rows, treeRow{kind: rowNewIsland})
	// Host terminals (operator shells on the daemon host) used to live at the
	// tail of this list; they now have their own pinned band above it. See
	// renderBand / bandKey.
	return rows
}

// orderedAgents reorders an island's agents so each agent-spawned sub-agent sits
// immediately after its spawner, and returns a parallel depth slice (0 =
// top-level, 1+ = nested under a spawner via AgentInfo.SpawnedBy). Order within
// each group is preserved. An agent whose SpawnedBy isn't present in the island
// (or empty) is top-level; any agent a cycle would otherwise hide is swept in at
// the end, so the list never silently drops a row.
func orderedAgents(agents []api.AgentInfo) (ordered []api.AgentInfo, depth []int) {
	present := make(map[string]bool, len(agents))
	for _, a := range agents {
		present[a.ID] = true
	}
	children := map[string][]api.AgentInfo{}
	for _, a := range agents {
		parent := a.SpawnedBy
		if parent == "" || !present[parent] {
			parent = "" // top-level (orphaned lineage shows at the root, not hidden)
		}
		children[parent] = append(children[parent], a)
	}
	seen := make(map[string]bool, len(agents))
	var walk func(parentID string, d int)
	walk = func(parentID string, d int) {
		for _, a := range children[parentID] {
			if seen[a.ID] {
				continue // cycle guard
			}
			seen[a.ID] = true
			ordered = append(ordered, a)
			depth = append(depth, d)
			walk(a.ID, d+1)
		}
	}
	walk("", 0)
	// Sweep any agent a cycle left unvisited so nothing disappears from the list.
	for _, a := range agents {
		if !seen[a.ID] {
			ordered = append(ordered, a)
			depth = append(depth, 0)
		}
	}
	return ordered, depth
}

const (
	lensOwn = iota // just the caller's own islands (the default)
	lensAll        // every island the caller can see (the host-owner's all-view)
)

// ownedIslands applies the ownership lens: in lensOwn, only the caller's own
// islands; in lensAll (or before the daemon reports the caller's owner id — see
// callerOwner), the full list unchanged. Fail-open on an empty callerOwner so the
// lens never hides everything on a daemon that predates the ownership model — it
// only ever narrows once we actually know who "you" are.
func (m tuiModel) ownedIslands() []api.IslandInfo {
	if m.ownerLens == lensAll || m.callerOwner == "" {
		return m.islands
	}
	out := make([]api.IslandInfo, 0, len(m.islands))
	for _, isl := range m.islands {
		if isl.Owner == m.callerOwner {
			out = append(out, isl)
		}
	}
	return out
}

// orderedIslands returns the islands in display order: the ownership-lensed set
// as-is, or — when grouped — reordered so islands sharing a repo are contiguous
// (first-seen repo order, original order within each repo). Drives both the row
// list and the rendered group headers, so navigation indices and headers stay
// consistent.
func (m tuiModel) orderedIslands() []api.IslandInfo {
	islands := m.ownedIslands()
	if !m.grouped {
		return islands
	}
	idx := map[string]int{}
	var groups [][]api.IslandInfo
	for _, isl := range islands {
		i, ok := idx[isl.Repo]
		if !ok {
			i = len(groups)
			idx[isl.Repo] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], isl)
	}
	out := make([]api.IslandInfo, 0, len(islands))
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// islandDisplay is the user-facing island name: its Title if set, else the slug.
func islandDisplay(isl api.IslandInfo) string {
	if isl.Title != "" {
		return isl.Title
	}
	return isl.Name
}

// islandByName finds a loaded island by name.
func (m tuiModel) islandByName(name string) (api.IslandInfo, bool) {
	for _, isl := range m.islands {
		if isl.Name == name {
			return isl, true
		}
	}
	return api.IslandInfo{}, false
}

// isHeadlessAgent reports whether the given agent (or, for agentID=="", the
// island's primary agent) has no attach surface and should open logs instead.
func (m tuiModel) isHeadlessAgent(island, agentID string) bool {
	isl, ok := m.islandByName(island)
	if !ok {
		return false
	}
	if agentID == "" {
		if len(isl.Agents) > 0 {
			return !isl.Agents[0].Attachable
		}
		return isl.Agent == api.AgentHeadless // older daemon: no Agents list
	}
	for _, a := range isl.Agents {
		if a.ID == agentID {
			return !a.Attachable
		}
	}
	return false
}

// agentGatewayPort returns the localhost gateway port for the agent (or the
// island's primary), and whether it has one. A gateway agent (OpenClaw, Letta,
// Goose) has a web/control UI that `dejima agent open` forwards; the TUI uses
// this to offer "open UI" instead of only logs.
func (m tuiModel) agentGatewayPort(island, agentID string) (int, bool) {
	isl, ok := m.islandByName(island)
	if !ok {
		return 0, false
	}
	typ := ""
	if agentID == "" {
		if len(isl.Agents) > 0 {
			typ = isl.Agents[0].Type
		} else {
			typ = isl.Agent
		}
	} else {
		for _, a := range isl.Agents {
			if a.ID == agentID {
				typ = a.Type
			}
		}
	}
	port := m.gatewayPorts[typ]
	return port, port > 0
}

// activateRow handles Enter/o on the selected row: affordance rows open the
// creator or add-agent flow; island and agent rows open a workspace, except
// headless agents, which open their logs (they have no attach surface).
// openActionMenu builds the context menu for the highlighted row, gated on the
// row kind and (for islands) running/hibernated state so it only ever offers
// actions that make sense right now. Returns ok=false for rows that have no
// menu (affordances), so ⏎ falls through to activateRow.
// openActionMenu opens the contextual settings menu for the highlighted row.
// Bound to `s`: an island row → island settings, an agent row → agent settings.
func (m tuiModel) openActionMenu() (tuiModel, bool) {
	return m.buildMenuFor(m.currentRow())
}

// buildMenuFor builds the contextual settings menu for a given row. Separate from
// openActionMenu so a level-nav button (e.g. an agent menu's "Island settings")
// can rebuild the menu for a different row without moving the list cursor. Each
// menu carries nav buttons at the top linking the three settings levels:
// Dejima (global) ← Island ← Agent.
func (m tuiModel) buildMenuFor(row treeRow) (tuiModel, bool) {
	// dejimaNav opens the global preferences overlay; present on every level.
	dejimaNav := actionMenuItem{label: "⚙  Dejima settings", nav: true, open: func(mm tuiModel) (tea.Model, tea.Cmd) {
		return mm.openSettings(), nil
	}}
	var (
		title string
		nav   []actionMenuItem
		items []actionMenuItem
	)
	switch row.kind {
	case rowIsland:
		isl, ok := m.islandByName(row.island)
		if !ok {
			return m, false
		}
		nav = []actionMenuItem{dejimaNav}
		title = "island · " + isl.Name + "  (" + isl.Container + ")"
		islandName := isl.Name
		if isl.Container == "running" {
			items = append(items,
				actionMenuItem{label: "Open (new tab)", key: "o"},
				actionMenuItem{label: "Attach in this terminal", key: "a"},
				actionMenuItem{label: "Add an agent", key: "+"},
			)
			if m.overview != nil && m.overview.SSHAddr != "" {
				items = append(items, actionMenuItem{label: "Open in VS Code / Cursor (/workspace)", key: "c"})
			}
			// Lifecycle (non-destructive): stop-and-keep, then the two halves of
			// rolling onto a new image — kept clear of the danger block at the bottom.
			//
			// REBUILD SITS ABOVE UPGRADE BECAUSE IT COMES FIRST. `dejima upgrade`
			// recreates a container against whatever image is already on the host; it
			// never builds one. This menu offered the second step and not the first,
			// so an operator who came here to roll an island forward could only do the
			// half that silently keeps the old image — the exact window c058652
			// patched (a new daemon mounting /opt/host/secrets.d while the old image's
			// load-secrets.sh still read /opt/host/secrets.env).
			//
			// `b` on the dashboard has always opened this confirm, and the Server menu
			// [H] already lists it as a host control. Neither is where someone looking
			// for "upgrade" looks. Reusing the same accelerator adds a place to find
			// the action, not a second meaning for the key.
			items = append(items,
				actionMenuItem{label: "Hibernate", key: "h"},
				rebuildImageItem(m.building),
				// Not "the current image": nothing here checks that the host's image is
				// current, and after this recreate the island is stamped with the DAEMON's
				// version either way (server.go, upgradeIsland) — so the word would be a
				// claim the code never verifies.
				actionMenuItem{label: "Upgrade to the image on the host (recreate — does not rebuild)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
					mm.confirm = &confirmPrompt{verb: "upgrade", island: islandName}
					return mm, nil
				}},
			)
		} else {
			items = append(items, actionMenuItem{label: "Wake", key: "w"})
		}
		// Config block, grouped: identity (rename + look), then compute, then the
		// permission/reach items contiguously (network → host files → tokens → spawn).
		items = append(items, actionMenuItem{label: "Rename", key: "e"})
		items = append(items, actionMenuItem{label: "Color & glyph… (visual identity)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
			return mm.openIdentityEditor(islandName)
		}})
		items = append(items, actionMenuItem{label: "Resources… (memory · CPU · OOM priority)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
			return mm.openResourceEditor(islandName)
		}})
		items = append(items, actionMenuItem{label: "Grants… (what it can reach)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
			return mm.openGrantsView(islandName)
		}})
		items = append(items, actionMenuItem{label: "Port scopes… (brokered host-file access)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
			return mm.openScopeView(islandName)
		}})
		items = append(items, actionMenuItem{label: "⇅  Import files… (brokered, ledgered)", boundary: true, open: func(mm tuiModel) (tea.Model, tea.Cmd) {
			return mm.openImportView(row.island)
		}})
		items = append(items, actionMenuItem{label: "🔑  Secrets… (tokens this island's tools use)", boundary: true, open: func(mm tuiModel) (tea.Model, tea.Cmd) {
			return mm.openSecretsView(islandName)
		}})
		items = append(items, actionMenuItem{label: "Sub-agent budget… (spawn grant)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
			return mm.openSpawnGrantEditor(islandName)
		}})
		if m.overview != nil && m.overview.SSHAddr != "" {
			items = append(items, actionMenuItem{label: "SSH setup (this device → every island)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
				return mm.startSSHSetup()
			}})
		}
		// Destructive block, grouped at the very bottom (both rendered in alarm color).
		if isl.Container == "running" {
			// Named for what it destroys. "Reset agent state" sounded like a restart
			// and sat in the same menu as one; it erases every agent's memory.
			items = append(items, actionMenuItem{label: "Erase all agent memory (conversations + logins)", key: "r", danger: true})
		}
		items = append(items, actionMenuItem{label: "Purge island", key: "d", danger: true})
	case rowAgent:
		isl, _ := m.islandWithAgentState(row.island)
		label := agentByID(isl, row.agentID).Label
		if label == "" {
			label = row.agentID
		}
		// Agent settings sit one level down: offer a jump to its island's settings
		// as well as the global Dejima settings.
		islandRow := treeRow{kind: rowIsland, island: row.island}
		nav = []actionMenuItem{dejimaNav, {label: "🏝  Island settings", nav: true, open: func(mm tuiModel) (tea.Model, tea.Cmd) {
			nm, ok := mm.buildMenuFor(islandRow)
			if !ok {
				return mm, nil
			}
			return nm, nil
		}}}
		title = "agent · " + label
		if _, isGW := m.agentGatewayPort(row.island, row.agentID); isGW {
			// A gateway agent (OpenClaw/Letta/Goose): its web UI is the point, so
			// lead with it. Logs stay one item down.
			gwIsland, gwAgent := row.island, row.agentID
			items = append(items,
				actionMenuItem{label: "Open UI (gateway)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
					return mm.openAgentGatewayUI(gwIsland, gwAgent)
				}},
				actionMenuItem{label: "View logs", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
					return mm.openAgentLogs(gwIsland, gwAgent)
				}},
			)
		} else if m.isHeadlessAgent(row.island, row.agentID) {
			items = append(items, actionMenuItem{label: "View logs", key: "o"})
		} else {
			items = append(items,
				actionMenuItem{label: "Open (new tab)", key: "o"},
				actionMenuItem{label: "Attach in this terminal", key: "a"},
			)
		}
		agentIsland, agentRowID := row.island, row.agentID
		// Restart, right under open/attach: the lifecycle block, mirroring the island
		// menu's ordering. This is the action an operator wants after adding a secret
		// or changing a model, and until now it existed only as `dejima agent restart`
		// on the CLI and as [R] inside the secrets pane. Someone looking for it here
		// found "Reset agent state" instead — a destructive near-homonym — which is
		// how an operator lost a working session. Resume is listed first and named for
		// what it preserves, because continuing the conversation is what people mean.
		if isl.Container == "running" {
			busy := agentIsBusy(agentByID(isl, agentRowID))
			items = append(items,
				actionMenuItem{label: "Restart (keeps its conversation)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
					mm.confirm = &confirmPrompt{verb: "restart-agent", island: agentIsland, agent: agentRowID, strict: busy}
					return mm, nil
				}},
				actionMenuItem{label: "Restart cold (starts a new conversation)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
					mm.confirm = &confirmPrompt{verb: "restart-agent-cold", island: agentIsland, agent: agentRowID, strict: busy}
					return mm, nil
				}},
			)
		}
		items = append(items,
			actionMenuItem{label: "Model / provider / key…", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
				return mm.openModelEditor(agentIsland, agentRowID)
			}},
			actionMenuItem{label: "Grants… (what its island can reach)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
				return mm.openGrantsView(agentIsland)
			}},
			actionMenuItem{label: "Rename (relabel)", key: "e"},
			actionMenuItem{label: "Remove agent", key: "x", danger: true},
		)
	default:
		return m, false
	}
	// Nav buttons ride at the top above a separator; the cursor lands on the first
	// real action so opening a menu and hitting ⏎ still does the obvious thing.
	//
	// Between them sit the boundary-crossing actions (import files, secrets),
	// hoisted out of wherever they were appended. Partitioning here rather than
	// asking every call site to append in the right order means a new boundary
	// action lands in the right group by setting one field, instead of by
	// remembering an ordering convention.
	boundary, rest := partitionBoundary(items)
	all := append(append(nav, boundary...), rest...)
	sel := len(nav)
	m.menu = &actionMenu{title: title, items: all, row: row, sel: sel}
	return m, true
}

// menuActionName is the part of a menu label an operator actually scans for: the
// action, without its trailing "(…)" gloss (which renders muted). Copy that tells
// someone to go find a menu item should name THIS, not the whole label — and
// should get it from here rather than keeping its own copy of the string.
func menuActionName(label string) string {
	if p := strings.Index(label, " ("); p >= 0 && strings.HasSuffix(label, ")") {
		return label[:p]
	}
	return label
}

// rebuildImageItem is the "rebuild the island image" row, shared by the Server
// menu [H] and every island's settings menu [s] so the two can't drift into
// naming the same action differently.
//
// It goes DISABLED while a build is in flight rather than staying selectable:
// the `b` handler already no-ops when m.building, and a menu row that visibly
// does nothing when chosen is the same failure as a button that lies — the
// operator can't tell "already running" from "didn't register".
func rebuildImageItem(building bool) actionMenuItem {
	if building {
		return actionMenuItem{label: "Rebuilding the island image… (in progress)", disabled: true}
	}
	return actionMenuItem{label: "Rebuild the island image (host-wide; islands pick it up on upgrade)", key: "b"}
}

// partitionBoundary splits menu items into the boundary-crossing group and
// everything else, preserving each group's relative order.
func partitionBoundary(items []actionMenuItem) (boundary, rest []actionMenuItem) {
	for _, it := range items {
		if it.boundary {
			boundary = append(boundary, it)
			continue
		}
		rest = append(rest, it)
	}
	return boundary, rest
}

// actionMenuKey drives the open menu: navigate, select (re-dispatching the
// chosen item's accelerator through handleKey), or close. Pressing an item's
// own accelerator key selects it directly.
func (m tuiModel) actionMenuKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+[", "q", "ctrl+c":
		m.menu = nil
		return m, nil
	case "j", "down":
		if m.menu.sel < len(m.menu.items)-1 {
			m.menu.sel++
		}
		return m, nil
	case "k", "up":
		if m.menu.sel > 0 {
			m.menu.sel--
		}
		return m, nil
	case "enter", "right", "l":
		return m.chooseMenuItem(m.menu.items[m.menu.sel])
	}
	// A direct accelerator press jumps straight to that item.
	for _, it := range m.menu.items {
		if it.key != "" && it.key == msg.String() {
			return m.chooseMenuItem(it)
		}
	}
	return m, nil
}

// chooseMenuItem closes the menu and replays the item's accelerator through the
// normal key path — the single dispatch point, so menu and hotkeys never drift.
// It first re-anchors the cursor to the row the menu was opened on: a background
// list refresh can reorder rows (islands sort running-first, so a state flip
// shifts selection), and the accelerator handlers act on currentRow — without
// this, a destructive action like purge could land on the wrong island.
func (m tuiModel) chooseMenuItem(it actionMenuItem) (tea.Model, tea.Cmd) {
	if it.disabled {
		return m, nil // context-only line (e.g. "daemon up to date") — nothing to do
	}
	global := m.menu.global
	target := m.menu.row
	m.menu = nil
	// A global menu (the Server menu [H]) isn't anchored to a list row, so there's
	// nothing to re-anchor — its items act on the host/daemon.
	if !global {
		idx := -1
		for i, r := range m.visibleRows() {
			if r == target {
				idx = i
				break
			}
		}
		if idx < 0 {
			// The row vanished while the menu was open (purged/closed elsewhere).
			m.lastError = "selection changed — reopen the menu"
			return m, nil
		}
		m.selected = idx
	}
	if it.open != nil {
		return it.open(m)
	}
	return m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(it.key)})
}

// startSSHSetup arms the account-wide SSH-setup confirm (authorize this machine's
// key fleet-wide + write ~/.ssh/config for every island), or explains the façade
// is off. Reachable from the Server menu [H] and the per-row settings menu [s];
// it used to be the top-level S key (now Settings).
func (m tuiModel) startSSHSetup() (tea.Model, tea.Cmd) {
	if m.overview == nil || m.overview.SSHAddr == "" {
		m.lastError = "ssh façade is off — start dejimad with --ssh (e.g. `dejima service install --ssh :2222`)"
		return m, nil
	}
	m.confirm = &confirmPrompt{verb: "setup-ssh"}
	return m, nil
}

// openServerMenu builds the Server menu [H] — host/daemon controls that used to be
// scattered across top-level keys. It mirrors the per-row settings menu ([s]) but
// is global (not anchored to a list row). The daemon self-update lives ONLY here,
// behind an explicit fleet-wide-restart warning, so it can never fire as a side
// effect of a routine keypress. The direct keys (/, b, R) still work; this is an
// additional, discoverable surface.
func (m tuiModel) openServerMenu() tuiModel {
	var items []actionMenuItem

	// Update daemon — the fleet-wide-restart action. Only actionable when the
	// daemon is actually behind; otherwise a greyed context line.
	if m.daemonUpdate {
		items = append(items, actionMenuItem{
			label: "Update daemon (RESTARTS it — closes all terminals fleet-wide)",
			open: func(mm tuiModel) (tea.Model, tea.Cmd) {
				mm.updateError = "" // clear a prior failure when retrying
				mm.confirm = &confirmPrompt{verb: "update-daemon"}
				return mm, nil
			},
		})
	} else {
		items = append(items, actionMenuItem{label: "Update daemon — up to date", disabled: true})
	}

	items = append(items, actionMenuItem{label: "Set up SSH (this device → every island)", open: func(mm tuiModel) (tea.Model, tea.Cmd) {
		return mm.startSSHSetup()
	}})
	items = append(items, rebuildImageItem(m.building))
	if m.hostTerminalsAvailable() {
		items = append(items, actionMenuItem{label: "Host terminals", key: "/"})
	}
	items = append(items, actionMenuItem{label: "Refresh", key: "R"})

	m.menu = &actionMenu{title: "Server · host & daemon", items: items, global: true}
	return m
}

// resourceEditor is the per-island Resources overlay (memory limit + OOM
// priority). Memory applies live; an OOM-priority change takes effect on the
// island's next restart (the daemon flags restart_required).
type resourceEditor struct {
	island  string
	field   int // 0 = memory, 1 = CPU, 2 = priority
	memSel  int
	cpuSel  int
	prioSel int
	busy    bool
}

// resEditorFields is the row count. Named so the key handler's bounds move
// with the rows: adding CPU otherwise meant finding three separate literals.
const resEditorFields = 3

var memPresets = []struct{ label, value string }{
	{"unlimited", ""}, {"2G", "2G"}, {"4G", "4G"}, {"8G", "8G"}, {"16G", "16G"},
}

// cpuPresets cap how many cores an island may take. Unlimited is first because
// it is what every island created so far actually has, so the overlay opens
// showing the truth rather than a suggestion.
//
// A cap does not stop agents working — it bounds how much of the host they
// take while they do. Seven agents under a 4-core cap all still run; they
// share four cores instead of saturating the box and killing the Docker VM.
var cpuPresets = []struct{ label, value string }{
	{"unlimited", ""}, {"1", "1"}, {"2", "2"}, {"4", "4"}, {"6", "6"}, {"8", "8"},
}

// prioPresets are ordered most→least protected; values match the api presets
// (critical +100 / normal 0 / expendable −100).
var prioPresets = []struct {
	label string
	value int
}{
	{"critical — killed last", 100},
	{"normal", 0},
	{"expendable — killed first (self-restarting brains)", -100},
}

// prioPresetIndex maps a stored priority to the nearest preset row (exact values
// land exactly; a custom stack-rank value buckets by sign).
func prioPresetIndex(v int) int {
	switch {
	case v > 0:
		return 0
	case v < 0:
		return 2
	default:
		return 1
	}
}

// oomTierLabel names a stored priority for display (nil = unset/default).
func oomTierLabel(v *int) string {
	if v == nil {
		return "normal"
	}
	switch {
	case *v > 0:
		return fmt.Sprintf("critical (%d)", *v)
	case *v < 0:
		return fmt.Sprintf("expendable (%d)", *v)
	default:
		return "normal"
	}
}

func (m tuiModel) openResourceEditor(island string) (tea.Model, tea.Cmd) {
	ed := &resourceEditor{island: island, memSel: 0, cpuSel: 0, prioSel: 1} // unlimited · unlimited · normal
	if m.detail != nil && m.detail.Name == island && m.detail.Resources != nil {
		r := m.detail.Resources
		for i, p := range memPresets {
			if p.value == r.Memory {
				ed.memSel = i
				break
			}
		}
		for i, p := range cpuPresets {
			if p.value == r.CPUs {
				ed.cpuSel = i
				break
			}
		}
		if r.OOMPriority != nil {
			ed.prioSel = prioPresetIndex(*r.OOMPriority)
		}
	}
	m.resEditor = ed
	return m, nil
}

func (m tuiModel) resEditorKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	ed := m.resEditor
	if ed.busy {
		return m, nil
	}
	switch msg.String() {
	case "esc", "ctrl+[", "q", "ctrl+c":
		m.resEditor = nil
		return m, nil
	case "down", "j":
		if ed.field < resEditorFields-1 {
			ed.field++
		}
		return m, nil
	case "up", "k":
		if ed.field > 0 {
			ed.field--
		}
		return m, nil
	case "left", "h":
		switch ed.field {
		case 0:
			ed.memSel = (ed.memSel - 1 + len(memPresets)) % len(memPresets)
		case 1:
			ed.cpuSel = (ed.cpuSel - 1 + len(cpuPresets)) % len(cpuPresets)
		default:
			ed.prioSel = (ed.prioSel - 1 + len(prioPresets)) % len(prioPresets)
		}
		return m, nil
	case "right", "l", " ":
		switch ed.field {
		case 0:
			ed.memSel = (ed.memSel + 1) % len(memPresets)
		case 1:
			ed.cpuSel = (ed.cpuSel + 1) % len(cpuPresets)
		default:
			ed.prioSel = (ed.prioSel + 1) % len(prioPresets)
		}
		return m, nil
	case "enter":
		ed.busy = true
		return m, m.applyResourcesCmd(ed.island,
			memPresets[ed.memSel].value, cpuPresets[ed.cpuSel].value, prioPresets[ed.prioSel].value)
	}
	return m, nil
}

type resourcesUpdatedMsg struct {
	island          string
	err             error
	restartRequired bool
}

func (m tuiModel) applyResourcesCmd(island, mem, cpus string, prio int) tea.Cmd {
	c := m.client
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		resp, err := c.UpdateIslandResources(ctx, island,
			api.UpdateResourcesRequest{Memory: &mem, CPUs: &cpus, OOMPriority: &prio})
		return resourcesUpdatedMsg{island: island, err: err, restartRequired: resp != nil && resp.RestartRequired}
	}
}

func (m tuiModel) renderResourceEditor() string {
	ed := m.resEditor
	var b strings.Builder
	b.WriteString(styleHeader.Render("Resources — " + ed.island))
	b.WriteString("\n\n")
	rows := [resEditorFields]struct{ label, val string }{
		{"Memory limit", memPresets[ed.memSel].label},
		{"CPU limit", cpuPresets[ed.cpuSel].label},
		{"OOM priority", prioPresets[ed.prioSel].label},
	}
	for i, r := range rows {
		lead := "   "
		val := styleMuted.Render("‹ ") + r.val + styleMuted.Render(" ›")
		if i == ed.field {
			lead = styleAccent.Render(" ▸ ")
			val = styleSelected.Render(" ‹ " + r.val + " › ")
		}
		b.WriteString(fmt.Sprintf("%s%-14s %s\n", lead, r.label, val))
	}
	b.WriteString("\n")
	if ed.busy {
		b.WriteString(styleAccent.Render("applying…"))
		return b.String()
	}
	b.WriteString(styleMuted.Render("↑/↓ field · ←/→ change · ⏎ apply · esc cancel"))
	b.WriteString("\n")
	b.WriteString(styleMuted.Render("memory + CPU apply live; OOM priority on next restart"))
	return b.String()
}

func (m tuiModel) activateRow() (tea.Model, tea.Cmd) {
	row := m.currentRow()
	switch row.kind {
	case rowSecrets:
		return m.openSecretsView(row.island)
	case rowNewIsland:
		return m.openCreator()
	case rowAddAgent:
		return m.openAgentAdder(row.island)
	}
	name := row.island
	if name == "" {
		return m, nil
	}
	if m.detail != nil && m.detail.Container != "running" {
		m.lastError = fmt.Sprintf("island %q is %s; `w` to wake it first", name, m.detail.Container)
		return m, nil
	}
	// Enter on an island row opens all of its (attachable) agents, each in its
	// own window — "jump into this island's work". The in-island shell moved to
	// `$`. (Agents are also openable one at a time via Enter on their own row.)
	if row.agentID == "" {
		return m.openIslandAgents(name)
	}
	// A key-requiring agent with no key configured is dead on arrival: its UI just
	// errors and its logs only echo "No API key found for provider …" — the exact
	// dead end operators kept landing in. Route Enter straight to the fix (the
	// provider/model/key editor) instead of opening a useless surface.
	if isl, ok := m.islandByName(name); ok {
		if a := agentByID(isl, row.agentID); a.AuthState == "missing-provider-auth" {
			prov := a.Provider
			if prov == "" {
				prov = "its provider"
			}
			mm, cmd := m.openModelEditor(name, row.agentID)
			if tm, ok := mm.(tuiModel); ok {
				tm.lastNotice = a.Type + " has no API key for " + prov +
					" — set it here; you'll be offered a recreate to apply it"
				return tm, cmd
			}
			return mm, cmd
		}
	}
	if _, isGW := m.agentGatewayPort(name, row.agentID); isGW {
		return m.openAgentGatewayUI(name, row.agentID)
	}
	if m.isHeadlessAgent(name, row.agentID) {
		return m.openAgentLogs(name, row.agentID)
	}
	if canOpenNewWindow() {
		if err := m.openInNewWindow(name, row.agentID, ""); err != nil {
			m.lastError = err.Error()
		}
		return m, nil
	}
	m.connectTo, m.connectAgent = name, row.agentID
	return m, tea.Quit
}

// openAllConfirmThreshold is the number of windows above which Enter-on-island
// asks before spawning them all (so a stray Enter on a big island can't blanket
// the screen in tabs).
const openAllConfirmThreshold = 4

// openAgentGatewayUI forwards a gateway agent's web UI to this machine and opens
// it (the TUI equivalent of `dejima agent open`), so an operator never has to
// drop to the CLI to reach an OpenClaw/Letta/Goose console.
//
// The one hard prerequisite is the SSH façade (the tunnel runs over it). Rather
// than spawn a window that fails, check first and point the operator at enabling
// it — the actionable nudge instead of a raw error.
func (m tuiModel) openAgentGatewayUI(name, agentID string) (tea.Model, tea.Cmd) {
	if m.overview == nil || m.overview.SSHAddr == "" {
		// The PANE, not lastError: the footer truncates at 60 chars and these
		// steps are ~180, so routing them through it showed the operator a red
		// bar cut off mid-command — a named prerequisite and no way to act on it.
		m.sshHelp = true
		return m, nil
	}
	// HELD IN-PROCESS, not in a spawned window. The window used to own the ssh
	// forward, so closing it killed the tunnel under an already-open browser tab
	// with nothing anywhere saying why. Now the lifetime is one sentence: the UI
	// works for as long as the dashboard is open.
	if m.tunnels == nil {
		// No registry (a test model, or a path that never got one). Fall back to
		// the old window rather than silently doing nothing.
		if !canOpenNewWindow() {
			m.lastNotice = "run `dejima agent open " + name + " " + agentID + "` in a terminal to reach its UI"
			return m, nil
		}
		if err := m.openAgentGatewayWindow(name, agentID); err != nil {
			m.lastError = "open gateway UI: " + err.Error()
		}
		return m, nil
	}

	// Already forwarding this agent: re-open the tab rather than starting a
	// second ssh onto a second port, which would strand the first tab.
	if fwd := m.tunnels.Get(name, agentID); fwd != nil {
		go func() { _ = openURL(fwd.URL) }()
		m.lastNotice = "reopening " + name + "'s gateway UI — the forward is already up"
		return m, nil
	}

	m.lastNotice = "connecting to " + name + "'s gateway…"
	return m, m.openGatewayCmd(name, agentID)
}

// gatewayOpenedMsg reports the result of establishing a forward.
type gatewayOpenedMsg struct {
	island, agentID string
	url             string
	err             error
}

// openGatewayCmd establishes the forward OFF the Update loop.
//
// Establishing one is slow — an ssh handshake, then a wait for the gateway to
// actually serve, which on a first launch means waiting out the framework's own
// install. Doing that inline would freeze the dashboard for minutes.
func (m tuiModel) openGatewayCmd(island, agentID string) tea.Cmd {
	c, tunnels := m.client, m.tunnels
	return func() tea.Msg {
		fwd, err := tunnels.openGatewayForAgent(context.Background(), c, island, agentID, nil)
		if err != nil {
			return gatewayOpenedMsg{island: island, agentID: agentID, err: err}
		}
		return gatewayOpenedMsg{island: island, agentID: agentID, url: fwd.URL}
	}
}

func (m tuiModel) onGatewayOpened(msg gatewayOpenedMsg) tuiModel {
	if msg.err != nil {
		// SAY THE ISLAND IS FINE. This runs straight after a create, and a first
		// launch installs the framework inside the container — which can outlast
		// the wait. "Couldn't open the UI" alone reads as "the create failed",
		// which is the shape the operator has already been burned by once with a
		// clone. The island exists; only the console is not up yet.
		m.lastError = msg.island + " is running — its gateway UI isn't reachable yet: " +
			msg.err.Error() + " (a first launch installs the framework inside the " +
			"island, which can take minutes; press ⏎ on the agent to try again)"
		return m
	}
	go func() { _ = openURL(msg.url) }()
	// Say what keeps it alive. The old notice was silent about that, which is how
	// a window nobody knew was load-bearing got closed.
	m.lastNotice = msg.island + "'s gateway UI is open — the forward stays up while this dashboard does"
	return m
}

// openIslandAgents opens one window per attachable agent on the island (Enter on
// an island row). It falls back to the in-island shell when there's nothing to
// open as windows — an empty or all-headless island, or a terminal that can't
// spawn windows — and confirms first past openAllConfirmThreshold.
func (m tuiModel) openIslandAgents(name string) (tea.Model, tea.Cmd) {
	ids := m.attachableAgentIDs(name)
	if !canOpenNewWindow() || len(ids) == 0 {
		return m.openIslandShell(name)
	}
	if len(ids) > openAllConfirmThreshold {
		m.confirm = &confirmPrompt{verb: "open-all-agents", island: name}
		return m, nil
	}
	return m.openAgents(name, ids)
}

// openAgents opens a window for each given agent id; errors surface but don't
// stop the rest from opening.
//
// Failures are AGGREGATED rather than assigned in the loop. Assigning
// m.lastError per iteration meant each failure overwrote the one before it, so
// a fan-out where every window failed reported a single message naming the last
// agent — indistinguishable from one unlucky agent among many that worked. That
// is the worst shape for this particular call: it is the only path that spawns
// N windows at once (Enter on an island row), so it is also the only one where
// a systemic failure looks local.
//
// Caveat worth knowing when reading a "success" here: on the Windows backend
// openWindowsTerminal runs `wt.exe … new-tab … cmd /c <inner>`, and .Run()
// reports whether WINDOWS TERMINAL started, not whether <inner> did. A tab that
// comes up showing a ConPTY launch error ("[error 0x… when launching …]") is
// invisible to us and counts as opened. Detecting that needs a handshake back
// from the spawned client, which does not exist yet.
func (m tuiModel) openAgents(name string, ids []string) (tea.Model, tea.Cmd) {
	// Inside tmux, a handful of agents tile into ONE window as panes: opening an
	// island means opening everything in it, and as tabs that buried the
	// dashboard under several lookalike titles. Falls through to one window per
	// agent when tmux is not the backend (macOS/Windows have no pane concept, so
	// the same keystroke must not mean different things on different machines),
	// when there are too many to tile, or if tmux refuses.
	if len(ids) > 1 && len(ids) <= paneSplitMax && os.Getenv("TMUX") != "" {
		if err := m.openAgentPanes(name, ids); err == nil {
			return m, nil
		}
	}
	var (
		failed   []string
		firstErr string
	)
	for _, id := range ids {
		if err := m.openInNewWindow(name, id, ""); err != nil {
			failed = append(failed, id)
			if firstErr == "" {
				firstErr = err.Error()
			}
		}
	}
	if len(failed) > 0 {
		m.lastError = openAgentsError(len(ids), failed, firstErr)
	}
	return m, nil
}

// openAgentsError renders the aggregate. A lone failure reads as its own error
// (adding "1 of 1" would be noise); several report the count and which agents,
// so a systemic failure is legible as one, with a representative cause attached.
func openAgentsError(total int, failed []string, firstErr string) string {
	if len(failed) == 1 {
		return firstErr
	}
	return fmt.Sprintf("%d of %d agent windows failed to open (%s): %s",
		len(failed), total, strings.Join(failed, ", "), firstErr)
}

// openIslandShell attaches the local terminal to the island's in-island shell at
// /workspace — in a new window when the terminal supports it, otherwise by
// quitting the TUI and attaching in place. Bound to `$`; also the Enter fallback
// when an island has no attachable agents.
func (m tuiModel) openIslandShell(name string) (tea.Model, tea.Cmd) {
	if canOpenNewWindow() {
		if err := m.openAgentWindow("shell", name, "", "", nil); err != nil {
			m.lastError = err.Error()
		}
		return m, nil
	}
	m.connectShell = name
	return m, tea.Quit
}

// attachableAgentIDs returns the island's attachable (non-headless) agent ids.
func (m tuiModel) attachableAgentIDs(name string) []string {
	isl, ok := m.islandByName(name)
	if !ok {
		return nil
	}
	var ids []string
	for _, a := range isl.Agents {
		if a.Attachable {
			ids = append(ids, a.ID)
		}
	}
	return ids
}

// openAgentLogs opens a headless agent's logs in a new window, or points the
// user at the CLI when no new-window backend is available.
func (m tuiModel) openAgentLogs(name, agentID string) (tea.Model, tea.Cmd) {
	// A GATEWAY AGENT'S OWN LOGS LIE ABOUT THEIR ADDRESS, and there is nothing we
	// can do about that inside the container: OpenClaw prints "localhost:61500"
	// because that is true where it is sitting, and it has no idea it is in an
	// island. The operator reasonably typed it into a browser on the host and got
	// nothing.
	//
	// So say it BESIDE the logs rather than trying to rewrite them. Rewriting an
	// agent's output stream to fix an address risks mangling legitimate lines, and
	// the note is what the operator needs anyway.
	if _, isGW := m.agentGatewayPort(name, agentID); isGW {
		m.lastNotice = "note: any localhost:PORT this agent prints is inside the island — " +
			"press ⏎ on it to open the UI from this machine"
	}
	if canOpenNewWindow() {
		if err := m.openAgentLogsWindow(name, agentID, ""); err != nil {
			m.lastError = err.Error()
		}
		return m, nil
	}
	hint := "dejima logs " + name + " --follow"
	if agentID != "" {
		hint = "dejima logs " + name + " --agent " + agentID + " --follow"
	}
	m.lastError = "headless agent — `" + hint + "`"
	return m, nil
}

// currentRow returns the selected tree row, or a zero row if none.
// selectedIslandName returns the island the cursor is on — the island itself,
// or the island owning the selected agent row. "" when nothing is selected.
func (m tuiModel) selectedIslandName() string {
	if r := m.currentRow(); r.island != "" {
		return r.island
	}
	if len(m.islands) == 1 {
		return m.islands[0].Name // unambiguous with a single island
	}
	return ""
}

func (m tuiModel) currentRow() treeRow {
	rows := m.visibleRows()
	if m.selected < 0 || m.selected >= len(rows) {
		return treeRow{}
	}
	return rows[m.selected]
}

// selectedName is the island of the current row (header or agent), used for
// island-level operations and detail fetching.
func (m tuiModel) selectedName() string {
	return m.currentRow().island
}

// selectedAgent is the agent id of the current row, or "" when an island header
// (or single-agent island) is selected — meaning the primary agent.
func (m tuiModel) selectedAgent() string {
	return m.currentRow().agentID
}

// rowCount is the number of navigable rows.
func (m tuiModel) rowCount() int {
	return len(m.visibleRows())
}

func sortIslands(in []api.IslandInfo) []api.IslandInfo {
	out := append([]api.IslandInfo(nil), in...)
	sort.Slice(out, func(i, j int) bool {
		// Running first, then alphabetic.
		ri := out[i].Container == "running"
		rj := out[j].Container == "running"
		if ri != rj {
			return ri
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// ---------------------------------------------------------------------------
// View
// ---------------------------------------------------------------------------

var (
	// THE PALETTE IS ADAPTIVE, and it has to be. These colors were picked
	// against a dark terminal and hardcoded, which made the whole TUI
	// near-invisible on a light one: #94a3b8 on white is about 2.3:1 against
	// WCAG AA's 4.5:1, and #e8f1ff / #eef3ff are white on white. An operator
	// on stock macOS Terminal reported it as "text contrast" and reasonably
	// could not tell whether the fault was his theme or ours. It was ours.
	//
	// The rule the gate enforces (TestPaletteForegroundsAreAdaptive): a style
	// that sets a FOREGROUND and no background is painted onto the terminal's
	// own background, which we do not control, so its color must be adaptive.
	// A style that sets BOTH — the broadcast bars, the selected row — carries
	// its own contrast and is left alone.
	//
	// Light variants are the Tailwind ramp two-to-three steps darker, each at
	// or above 4.5:1 on white; dark variants are exactly what shipped before,
	// so nothing changes on a dark terminal.
	cDim    = lipgloss.AdaptiveColor{Light: "#475569", Dark: "#94a3b8"} // muted body, headers, footer
	cText   = lipgloss.AdaptiveColor{Light: "#1e293b", Dark: "#e8f1ff"} // emphasis
	cStrong = lipgloss.AdaptiveColor{Light: "#0f172a", Dark: "#eef3ff"} // titles
	cOK     = lipgloss.AdaptiveColor{Light: "#047857", Dark: "#34d399"} // running
	cBad    = lipgloss.AdaptiveColor{Light: "#b91c1c", Dark: "#f87171"} // errored
	cAttn   = lipgloss.AdaptiveColor{Light: "#92400e", Dark: "#fbbf24"} // waiting / needs you
	cFaint  = lipgloss.AdaptiveColor{Light: "#64748b", Dark: "#6b7a90"} // sub-agents, dimmer than cDim on both
	// The selected row paints its OWN ground, so it does not need to adapt for
	// legibility — but styleFirstRun shares this background by invariant
	// (TestFirstRunRowUsesTheCallToActionGold) and carries cAttn on top of it.
	// On a light terminal cAttn is #92400e, which is unreadable on dark navy,
	// so the pair adapts together or not at all.
	cSelFg      = lipgloss.AdaptiveColor{Light: "#0f172a", Dark: "#ffffff"}
	cSelBg      = lipgloss.AdaptiveColor{Light: "#cbd5e1", Dark: "#1c3358"}
	cBorder     = lipgloss.AdaptiveColor{Light: "#94a3b8", Dark: "#1c3358"}
	cBorderMenu = lipgloss.AdaptiveColor{Light: "#64748b", Dark: "#3b5b8f"}

	stylePane      = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cBorder).Padding(0, 1)
	styleHeader    = lipgloss.NewStyle().Foreground(cDim).Bold(true)
	styleTitle     = lipgloss.NewStyle().Foreground(cStrong).Bold(true)
	styleMuted     = lipgloss.NewStyle().Foreground(cDim)
	styleAccent    = lipgloss.NewStyle().Foreground(cText)
	styleSelected  = lipgloss.NewStyle().Foreground(cSelFg).Background(cSelBg)
	styleRunning   = lipgloss.NewStyle().Foreground(cOK)
	styleHibernate = lipgloss.NewStyle().Foreground(cDim)
	styleErrored   = lipgloss.NewStyle().Foreground(cBad)
	styleWaiting   = lipgloss.NewStyle().Foreground(cAttn)
	styleNeedsYou  = lipgloss.NewStyle().Foreground(cAttn).Bold(true) // the one call-to-action state — bold so it pops out of a quiet fleet
	// styleFirstRun is "+ Set up your first island" on an empty fleet: the
	// call-to-action gold of styleNeedsYou, on the selected row's background.
	//
	// GOLD because on this screen it is not one option among rows — it is the
	// only thing to do, which is the same claim styleNeedsYou makes about an
	// agent waiting on you. Reusing that color keeps "this wants you" a single
	// visual idea rather than two.
	//
	// THE BACKGROUND STAYS. The row is genuinely selected and Enter already
	// works; without the highlight it read as decoration and people didn't know
	// it was the thing to press. Color adds emphasis here, it does not replace
	// the selection signal.
	styleFirstRun = lipgloss.NewStyle().Foreground(cAttn).Bold(true).
			Background(cSelBg)
	// styleSubAgent renders agent-spawned sub-agent rows: dimmer than styleMuted
	// and italic, so a transient sub-agent reads as subordinate to its spawner.
	styleSubAgent = lipgloss.NewStyle().Foreground(cFaint).Italic(true)
	styleFooter   = lipgloss.NewStyle().Foreground(cDim)
	// styleBroadcast is the attention bar for the header's top line: amber
	// background, near-black bold text. Amber, not red — an update is attention,
	// not danger; red stays reserved for PANIC/errors so the two never blur.
	styleBroadcast = lipgloss.NewStyle().Foreground(lipgloss.Color("#0b1220")).Background(lipgloss.Color("#fbbf24")).Bold(true)
	// styleErrorBroadcast is the attention bar for a failed action (e.g. a
	// self-update that errored) — red where styleBroadcast is amber, so a failure
	// reads as a failure, not just news.
	styleErrorBroadcast = lipgloss.NewStyle().Foreground(lipgloss.Color("#fef2f2")).Background(lipgloss.Color("#b91c1c")).Bold(true)
	// styleSuccessBroadcast (green) confirms an update landed cleanly. It's the
	// only broadcast that self-fades — a brief "done", not standing news.
	styleSuccessBroadcast = lipgloss.NewStyle().Foreground(lipgloss.Color("#f0fdf4")).Background(lipgloss.Color("#16a34a")).Bold(true)
	// styleWarnBroadcast (orange) flags an update that needs the user to act
	// (restart to apply). Sticky — distinct from the amber "update available"
	// prompt (news) and the red failure, so attention ≠ done ≠ broken.
	styleWarnBroadcast = lipgloss.NewStyle().Foreground(lipgloss.Color("#1a1205")).Background(lipgloss.Color("#fb923c")).Bold(true)
	// styleMenuBox frames the per-row action popup — a brighter border than the
	// panes so it reads as a modal floating above them.
	styleMenuBox = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cBorderMenu).Padding(0, 2)
)

func (m tuiModel) View() string {
	if m.width == 0 {
		return styleAccent.Render("loading…")
	}

	header := m.renderHeader()
	// PANIC overrides everything — show it first, in alarm styling.
	if banner := m.renderPanicBanner(); banner != "" {
		header = lipgloss.JoinVertical(lipgloss.Left, header, banner)
	}
	// Substrate warning: the Docker VM is too small for the host, so islands will
	// OOM no matter what per-island knobs you set (#23). Sits below PANIC.
	if banner := m.renderVMBanner(); banner != "" {
		header = lipgloss.JoinVertical(lipgloss.Left, header, banner)
	}
	// The update broadcast now lives inside the header (its top line / a compact
	// chip), so body sizing via header height accounts for it automatically.
	hh := lipgloss.Height(header)

	// Full-pane overlays take over the body + footer.
	if m.creator != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.creator.view(m.width - 6))
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.switcher != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.switcher.view())
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.agentAdder != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.agentAdder.view())
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.sshHelp {
		enable, exact := enableFacadeCommand()
		label := m.activeLabel
		if label == "" {
			label = m.activeHost
		}
		content := sshFacadeHelpPane(label, m.activeHost != "", enable, exact)
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(content)
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.help {
		// The help lists every key across four sections — taller than the screen,
		// so window it (scrollWindow adds a "↕ a–b of n" hint) and let PgUp/PgDn/jk
		// scroll. Opening always resets to the top, so the title is visible.
		content, _ := scrollWindow(m.renderHelp(), m.helpInnerHeight(), m.helpScroll)
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(content)
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.menu != nil {
		// Centered popup over an empty field — same modal treatment as the other
		// overlays, but compact (a bordered box centered in the body area).
		box := styleMenuBox.Render(m.renderActionMenu())
		body := lipgloss.Place(m.width-2, m.height-hh-2, lipgloss.Center, lipgloss.Center, box)
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.confirm != nil {
		// Same centered-modal treatment as the menu — a destructive confirm
		// (purge / force-purge / remove-agent) must be unmissable, not a thin
		// footer line that scrolls off the bottom.
		box := styleMenuBox.Render(m.renderConfirm())
		body := lipgloss.Place(m.width-2, m.height-hh-2, lipgloss.Center, lipgloss.Center, box)
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.settings != nil {
		box := styleMenuBox.Render(m.renderSettings())
		body := lipgloss.Place(m.width-2, m.height-hh-2, lipgloss.Center, lipgloss.Center, box)
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.resEditor != nil {
		box := styleMenuBox.Render(m.renderResourceEditor())
		body := lipgloss.Place(m.width-2, m.height-hh-2, lipgloss.Center, lipgloss.Center, box)
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.spawnGrant != nil {
		box := styleMenuBox.Render(m.renderSpawnGrantEditor())
		body := lipgloss.Place(m.width-2, m.height-hh-2, lipgloss.Center, lipgloss.Center, box)
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.modelEditor != nil {
		box := styleMenuBox.Render(m.renderModelEditor())
		body := lipgloss.Place(m.width-2, m.height-hh-2, lipgloss.Center, lipgloss.Center, box)
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.audit != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.renderAuditView())
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.grants != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.renderGrantsView())
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.scope != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.renderScopeView())
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.approvals != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.renderApprovalsView())
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.identity != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.renderIdentityView())
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.team != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.renderTeamView())
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.github != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.renderGithubView())
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.importPane != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.renderImport())
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.secretsPane != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.secretsPane.view(m.width - 4))
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.restartPane != nil {
		body := stylePane.Width(m.width - 2).Height(m.height - hh - 2).Render(m.restartPane.view(m.width - 4))
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}
	if m.aggregate != nil {
		box := styleMenuBox.Render(m.renderAggregateView())
		body := lipgloss.Place(m.width-2, m.height-hh-2, lipgloss.Center, lipgloss.Center, box)
		return lipgloss.JoinVertical(lipgloss.Left, header, body)
	}

	footer := m.renderFooter()
	// The pinned host-terminal band sits between the header and the island list;
	// the body sizes off (header + band) height so nothing is pushed off-screen.
	band, bandH := m.renderBand(m.width - 2)
	// Observed agents get a SIBLING region directly beneath the host band, not a
	// row in the island tree: the two ungated regions sit adjacent, above the
	// tree, and everything below them is the contained half of the screen. See
	// tui_observed.go for why this copies the band's grammar rather than
	// inventing a second treatment.
	obs, obsH := m.renderObservedRegion(m.width - 2)
	body := m.renderBody(hh + bandH + obsH)
	parts := []string{header}
	if band != "" {
		parts = append(parts, band)
	}
	if obs != "" {
		parts = append(parts, obs)
	}
	return lipgloss.JoinVertical(lipgloss.Left, append(parts, body, footer)...)
}

// renderPanicBanner returns an alarm banner while the daemon is in panic mode
// (every island stopped, auto-restart blocked), or "" otherwise.
func (m tuiModel) renderPanicBanner() string {
	if m.overview == nil || !m.overview.Panicked {
		return ""
	}
	msg := " ⛔ PANIC — all islands stopped, auto-restart blocked   ·   run: dejima panic --clear "
	if w := m.width - 2; w > 0 {
		return styleErrored.Width(w).Render(msg)
	}
	return styleErrored.Render(msg)
}

// renderVMBanner warns when the container runtime's VM is far smaller than the
// host — the substrate-level cause of island OOMs (#23). Amber (attention), not
// red (PANIC). Uses the daemon-reported host/VM figures so it's correct even
// when the TUI runs on a different machine than the daemon.
func (m tuiModel) renderVMBanner() string {
	o := m.overview
	if o == nil || !vmmem.Undersized(o.HostMemoryBytes, o.VMMemoryBytes) {
		return ""
	}
	msg := fmt.Sprintf(" ⚠ Docker VM has %s of %s host RAM — islands share this whole pool and will OOM. Fix: dejima doctor --fix   ·   or: colima start --memory %d ",
		humanBytes(o.VMMemoryBytes), humanBytes(o.HostMemoryBytes), o.VMRecommendedBytes>>30)
	if w := m.width - 2; w > 0 {
		return styleBroadcast.Width(w).Render(msg)
	}
	return styleBroadcast.Render(msg)
}

// updateParts returns the "client X→Y · daemon X→Y" fragment naming whatever is
// behind the latest release, or "" when up to date. Broadcast in the header's top
// line (full mode) and as a chip on the right (compact). [U] applies whichever is
// behind — a client self-update (replace this binary), a daemon self-update
// (operator endpoint → daemon updates and restarts), or, with both stale, client
// then daemon. (Earlier this hinted "run: dejima update", which is wrong for a
// daemon-only update from a remote client — that command updates the client.)
func (m tuiModel) updateParts() string {
	var parts []string
	if m.clientUpdate {
		parts = append(parts, fmt.Sprintf("client %s→%s", version.Version, m.latestRelease))
	}
	if m.daemonUpdate && m.overview != nil {
		parts = append(parts, fmt.Sprintf("daemon %s→%s", m.overview.DaemonVersion, m.latestRelease))
	}
	return strings.Join(parts, " · ")
}

// announcement is the header's single broadcast slot: the most important thing to
// tell the user right now, or ok=false when there's nothing. It's deliberately a
// general slot — today the only source is an available update, but other
// transient, attention-worthy state (skew warnings, daemon notices) should reuse
// it rather than grow a new banner each time. `full` fills the top line in the
// roomy header; `short` is the chip for the compact one. Highest priority wins;
// PANIC stays its own override (renderPanicBanner) since it supersedes the UI.
func (m tuiModel) announcement() (full, short string, style lipgloss.Style, ok bool) {
	switch {
	case len(m.pendingActions) > 0:
		// Cross-island actions awaiting your decision — the headline safety moment,
		// so it outranks update news. Red + loud when any pending action is
		// destructive (which the gate never auto-approves), amber otherwise.
		n := len(m.pendingActions)
		st, tail := styleBroadcast, "await approval"
		for _, a := range m.pendingActions {
			if a.Tier == link.TierDestructive {
				st, tail = styleErrorBroadcast, "need approval — destructive!"
				break
			}
		}
		return fmt.Sprintf(" ! %d cross-island action(s) %s   ·   [V] review", n, tail),
			fmt.Sprintf(" ! %d to approve ", n), st, true
	case m.updating != "":
		// An update is being applied right now. A source daemon update rebuilds for
		// tens of seconds before restarting; without this in-progress banner the TUI
		// looks frozen between the keypress and the result. Blue; cleared by the
		// result (applied / restart-pending / error).
		return " ⟳ " + m.updating,
			" ⟳ updating… ", styleWarnBroadcast, true
	case m.building:
		// Same reasoning as m.updating: a cold-cache image build runs for minutes
		// with no other feedback than a footer glyph that any error or notice hides,
		// so the header says it plainly for as long as it's in flight.
		return " ⟳ building the island image — minutes on a cold cache, seconds if Docker can reuse its layers",
			" ⟳ building image ", styleWarnBroadcast, true
	case m.updateError != "":
		// A failed self-update outranks everything else here and stays put (red)
		// until retried [U] or dismissed [esc] — never wiped by a poll.
		return " ⚠ " + m.updateError + "   ·   [U] retry · [esc] dismiss",
			" ⚠ update failed ", styleErrorBroadcast, true
	case m.restartPending != "":
		// An applied-but-not-yet-active update: outstanding user action, so it
		// sticks (orange) until they restart or dismiss it.
		return " ⟳ " + m.restartPending + "   ·   [esc] dismiss",
			" ⟳ restart to apply ", styleWarnBroadcast, true
	case m.imageBuiltPending != "":
		return " ✓ " + m.imageBuiltPending + "   ·   [esc] dismiss",
			" ✓ image built ", styleWarnBroadcast, true
	case m.updateApplied != "":
		// A clean landing — green, and it fades on its own (updateNoticeFadedMsg).
		return " ✓ " + m.updateApplied,
			" ✓ updated ", styleSuccessBroadcast, true
	case m.clientUpdate, m.daemonUpdate:
		// [U] applies the update — the client first, then the daemon if it's behind.
		// updateParts() names whichever is stale (client / daemon / both). A daemon
		// update goes through the fleet-wide-restart warning + attach-gate; also
		// reachable via the Server menu [H].
		return " ⬆ update available: " + m.updateParts() + "   ·   [U] update",
			" ⬆ [U] update ", styleBroadcast, true
	}
	return "", "", lipgloss.Style{}, false
}

// asciiLogo is a terminal rendering of assets/logo-transparent.png: the
// island is an annulus sector (parallel top/bottom arcs joined by angled
// sides), with a gate hanging from the bottom arc and a bridge crossing
// beneath the curved shore. Every line is padded to the same 35-column
// width (artwork is 29 cols centered with a 3-col margin each side) so it
// composes as a block.
var asciiLogo = []string{
	"         ################          ",
	"      ####              ####       ",
	"   ####                     ####   ",
	"      ##      ######      ###      ",
	"       #########  ##########       ",
	"              ##  ##               ",
	"          ######  ######           ",
	"      ####              #####      ",
}

// asciiLogoSmall is the same mark drawn at half scale (7 rows, 21 cols) for
// narrow terminals that can't fit asciiLogo beside the info lines. Artwork is
// 17 cols centered with a 2-col margin each side; every line is symmetric
// about the field center.
var asciiLogoSmall = []string{
	"    #############    ",
	"  ####         ####  ",
	"   ###         ###   ",
	"    #####   #####    ",
	"         ###         ",
	"   ######   ######   ",
	"  ##             ##  ",
}

func (m tuiModel) renderHeader() string {
	label := m.activeLabel
	// The header is the ONE place demo mode was still showing the real world.
	// Everything below it is synthetic — tui_demo.go exists so a site recording
	// leaks no repos, paths or secrets — while the header went on printing the
	// operator's actual daemon target. A capture for the public site carried
	// `host.docker.internal:7274` in all 17 frames, which is a host name on a
	// landing page and, on a tailnet-hosted fleet, a machine address.
	//
	// Stubbed here rather than at the field, because activeHost is load-bearing
	// for reconnects and the switcher; only its DISPLAY is a leak.
	if m.demo {
		label = "minion.tail-scale.ts.net:7273"
		if m.activeSource == "local" {
			label = "local"
		}
	}
	if label == "" {
		if m.activeHost == "" {
			label = "local"
		} else {
			label = m.activeHost
		}
	}

	// Flag an env-sourced target: DEJIMA_HOST overrides any saved profile, so a
	// stale export silently wins — making that visible is the whole point.
	envNote := ""
	if m.activeSource == "env" && !m.demo {
		// "(env)" is a warning that a stale DEJIMA_HOST is overriding a profile.
		// True of the capture machine, meaningless on a landing page, and it
		// would be the only word in the demo that is about the recorder rather
		// than about Dejima.
		envNote = " (env)"
	}

	// Compact single-line header when the terminal can't spare the rows, or
	// is too narrow for the info lines beside even the small logo (longest
	// info line is 69 cols; small logo + chrome is 21 + 9 = 30).
	if m.height < 24 || m.width < 99 {
		title := styleTitle.Render("Dejima")
		right := styleMuted.Render(label + envNote + " ⚙ [s]")
		if _, short, style, ok := m.announcement(); ok {
			// No room for the full bar; a highlighted chip still draws the eye.
			right = style.Render(short) + " " + right
		}
		pad := m.width - lipgloss.Width(title) - lipgloss.Width(right) - 2
		if pad < 1 {
			pad = 1
		}
		return " " + title + strings.Repeat(" ", pad) + right
	}

	// Always use the small mark, regardless of width. The responsive larger logo
	// is kept (commented out) so it's trivially recoverable if we want it back;
	// the blank reference keeps it from reading as dead code to the linter.
	var _ = asciiLogo
	logoArt := asciiLogoSmall
	// logoArt := asciiLogo
	// if m.width < 113 {
	// 	logoArt = asciiLogoSmall
	// }

	logoLines := make([]string, len(logoArt))
	for i, l := range logoArt {
		logoLines[i] = styleAccent.Render(l)
	}
	logo := strings.Join(logoLines, "\n")

	// server: <label>  ·  [C] switch  [·  local: <model>]
	// [C] opens the connection switcher (also at Settings → Connection target).
	// It said [s] until `s` became the row menu, at which point the header was
	// pointing the operator at a menu for the island they happened to be on —
	// so the key named here and the key that switches must stay the same one,
	// which TestHeaderSwitchKeyActuallySwitches holds down.
	//
	// WHAT EARNS A PLACE HERE is a property of the server you are pointed at
	// that changes what you would do next. `[I] team` and the ssh address did
	// not: team is an occasional administrative errand, and the ssh address is
	// a value you copy once when wiring up an editor and never read again. Both
	// sat on every redraw of every session. They now live in Settings (Team &
	// invites; SSH access), which is where the rest of the once-in-a-while
	// configuration already is — nothing was removed, only moved off the line
	// you read constantly. The [I] key itself still works.
	//
	// The local-model note replaces them because it IS decision-shaping: it is
	// the difference between an agent you pay per token for and one you do not,
	// and it was previously invisible outside a settings sub-page.
	infoW := m.width - lipgloss.Width(logoArt[0]) - 9

	serverLine := styleMuted.Render("server: ") + styleAccent.Render(label)
	if m.activeSource == "env" {
		serverLine += styleMuted.Render(" via $DEJIMA_HOST")
	}
	serverLine += styleMuted.Render("  ·  ") + styleAccent.Render("["+switchKey+"]") + styleMuted.Render(" switch")
	if note := localHeaderNote(m.localModels); note != "" {
		serverLine += styleMuted.Render("  ·  ") + styleAccent.Render(note)
	}
	// Storage earns the line on the rule stated above: it is the difference
	// between creating another island and clearing one out first, and it was
	// previously only reachable by knowing to press `%`.
	//
	// It goes on LAST and in whichever form fits, because the info block is
	// rendered with MaxWidth, which TRUNCATES rather than wraps — an over-long
	// line would silently lose its tail, and the tail is where the new note
	// sits. So the full note is tried, then the short one, then nothing; the
	// pieces already on the line keep their place either way.
	if full, short := diskHeaderNotes(m.overview); full != "" {
		for _, note := range []string{full, short} {
			cand := serverLine + styleMuted.Render("  ·  ") + styleAccent.Render(note)
			if lipgloss.Width(cand) <= infoW {
				serverLine = cand
				break
			}
		}
	}

	// The top line is the announcement bar: normally blank (keeping the 7-row
	// info block aligned with the logo), but a full-width highlighted broadcast
	// when there's something to say (an available update, today).
	topLine := ""
	if full, _, style, ok := m.announcement(); ok {
		// Clip to infoW BEFORE styling: .Width() pads to infoW but *wraps* anything
		// longer, and a banner that grows to two rows pushes the 7-row info block out
		// of alignment with the logo. At the narrow end of full-header mode (width 99)
		// infoW is only ~55 columns, which most banner texts exceed.
		topLine = style.Width(infoW).Render(truncateDisplay(full, infoW))
	}

	// The two former subtitle lines are collapsed into one, freeing a row for a
	// rotating Tip (feature discovery) under the tagline. The Tip is one short
	// line; the full set lives in `?` help.
	tipLine := styleAccent.Render("Tip") + styleMuted.Render("  "+currentTip(m.tipTick))
	info := strings.Join([]string{
		topLine,
		styleTitle.Render("Dejima") + styleMuted.Render(" — isolated islands for AI coding agents, on your own hardware"),
		"",
		// The static "each island is a repo in its own container" line explained
		// the product to someone already looking at it, every single frame. The
		// rotating tip earns that row instead.
		//
		// Tip sits directly ON the key legend deliberately: both answer "what can
		// I do here", so they read as one block. The spare row goes below them
		// instead, separating that guidance from the server line, which is status
		// rather than something to act on. Floating the tip between two blanks
		// left it looking orphaned. Still exactly 7 rows, to match the logo.
		tipLine,
		styleAccent.Render("↑/↓") + styleMuted.Render(" pick  ·  ") + styleAccent.Render("⏎") + styleMuted.Render(" open agent(s)  ·  ") + styleAccent.Render(">") + styleMuted.Render(" shell  ·  ") + styleAccent.Render("s") + styleMuted.Render(" settings  ·  ") + styleAccent.Render("?") + styleMuted.Render(" help"),
		"",
		serverLine,
	}, "\n")
	info = lipgloss.NewStyle().MaxWidth(infoW).Render(info)

	box := lipgloss.JoinHorizontal(lipgloss.Top, logo, "   ", info)
	return stylePane.Width(m.width - 2).Render(box)
}

func (m tuiModel) renderBody(headerHeight int) string {
	// The island/agent list is the information-dense star of the dashboard, so
	// give it the larger share (~4/7) — a full agent row (name + type + uptime +
	// state) runs wide. The detail pane keeps a floor so it stays readable; on a
	// narrow terminal the detail floor wins and the list gives way.
	leftW := m.width * 4 / 7
	rightW := m.width - leftW - 4
	if rightW < 28 {
		rightW = 28
		leftW = m.width - rightW - 4
	}
	if leftW < 30 {
		leftW = 30
	}
	// -5 = 3 footer lines (health strip + two key-hint rows) + the body pane's
	// top/bottom border.
	bodyHeight := m.height - headerHeight - 5
	if bodyHeight < 5 {
		bodyHeight = 5
	}
	innerH := bodyHeight - 2 // pane content area, minus the top+bottom border

	// Both panes are windowed to innerH lines so they can never grow taller than
	// the screen and push the header above the fold. The list follows the cursor;
	// the detail panel scrolls with PgUp/PgDn (m.detailScroll). MaxHeight is a
	// belt-and-suspenders clip in case a content line wraps.
	listContent, selLine := m.renderList(leftW - 4)
	listView := followWindow(listContent, innerH, selLine)
	detailView, _ := scrollWindow(m.renderDetail(rightW-4), innerH, m.detailScroll)

	left := stylePane.Width(leftW).Height(bodyHeight).MaxHeight(bodyHeight).Render(listView)
	right := stylePane.Width(rightW).Height(bodyHeight).MaxHeight(bodyHeight).Render(detailView)

	body := lipgloss.JoinHorizontal(lipgloss.Top, left, right)

	return body
}

// scrollWindow returns the innerH-line slice of content at the given offset,
// plus the maximum offset. When content fits, it's returned unchanged (maxOff 0).
// When it doesn't, one line is reserved for a "↕ a–b of n" position hint.
func scrollWindow(content string, innerH, offset int) (string, int) {
	if innerH <= 0 {
		return "", 0
	}
	lines := strings.Split(content, "\n")
	if len(lines) <= innerH {
		return content, 0
	}
	visN := innerH - 1 // reserve the last line for the position hint
	if visN < 1 {
		visN = 1
	}
	maxOff := len(lines) - visN
	if offset > maxOff {
		offset = maxOff
	}
	if offset < 0 {
		offset = 0
	}
	hint := fmt.Sprintf("  ↕ %d–%d of %d (PgUp/PgDn)", offset+1, offset+visN, len(lines))
	return strings.Join(lines[offset:offset+visN], "\n") + "\n" + styleMuted.Render(hint), maxOff
}

// followWindow windows content to innerH lines, scrolled so selLine stays
// visible — the list viewport that follows the cursor (no scroll keys needed).
func followWindow(content string, innerH, selLine int) string {
	if innerH <= 0 {
		return ""
	}
	lines := strings.Split(content, "\n")
	if len(lines) <= innerH {
		return content
	}
	visN := innerH - 1
	if visN < 1 {
		visN = 1
	}
	offset := 0
	if selLine >= visN { // keep the selection on the last visible row
		offset = selLine - visN + 1
	}
	if maxOff := len(lines) - visN; offset > maxOff {
		offset = maxOff
	}
	hint := fmt.Sprintf("  ↕ %d–%d of %d", offset+1, offset+visN, len(lines))
	return strings.Join(lines[offset:offset+visN], "\n") + "\n" + styleMuted.Render(hint)
}

// bodyInnerHeight is the per-pane content height — what scrollWindow/followWindow
// window to. Mirrors the arithmetic in renderBody so the scroll-key handler can
// clamp against the same bound the renderer uses.
func (m tuiModel) bodyInnerHeight() int {
	bodyHeight := m.height - lipgloss.Height(m.renderHeader()) - 5
	if bodyHeight < 5 {
		bodyHeight = 5
	}
	return bodyHeight - 2
}

// helpInnerHeight is the visible content height of the help overlay pane: the
// full-width body (m.height - header - 2) minus the pane's top+bottom border.
func (m tuiModel) helpInnerHeight() int {
	h := m.height - lipgloss.Height(m.renderHeader()) - 4
	if h < 3 {
		h = 3
	}
	return h
}

// scrollHelpLines moves the help overlay by delta lines, clamped to content
// (0..maxOff), so PgUp/PgDn/jk can never scroll past either end.
func (m tuiModel) scrollHelpLines(delta int) tuiModel {
	_, maxOff := scrollWindow(m.renderHelp(), m.helpInnerHeight(), 0)
	m.helpScroll += delta
	if m.helpScroll > maxOff {
		m.helpScroll = maxOff
	}
	if m.helpScroll < 0 {
		m.helpScroll = 0
	}
	return m
}

// scrollDetail moves the detail panel by `pages` (±1), clamped to content.
func (m tuiModel) scrollDetail(pages int) tuiModel {
	innerH := m.bodyInnerHeight()
	_, maxOff := scrollWindow(m.renderDetail(0), innerH, 0)
	step := innerH - 1
	if step < 1 {
		step = 1
	}
	m.detailScroll += pages * step
	if m.detailScroll > maxOff {
		m.detailScroll = maxOff
	}
	if m.detailScroll < 0 {
		m.detailScroll = 0
	}
	return m
}

// The island list's cursor, in its two states. Filled while the list has the
// keys; hollow while another region (today only the host-terminal band) has
// them. The pair is a GLYPH difference, not just a color one, so "who gets the
// next keystroke" is answerable from a screenshot.
const (
	cursorFocused = "▶"
	cursorBlurred = "▹"
)

func (m tuiModel) renderList(width int) (string, int) {
	if len(m.islands) == 0 {
		if m.lastError != "" {
			if m.daemonHelp != nil {
				return renderDaemonHelp(*m.daemonHelp), -1
			}
			return styleErrored.Render("error: "+m.lastError) + "\n\n" + styleMuted.Render("(daemon unreachable?)"), -1
		}
		// AN EMPTY LIST IS NOT PROOF OF AN EMPTY FLEET. The overview counts the
		// same projects the list enumerates, so the two disagreeing means the list
		// is wrong — and rendering that as "set up your first island" tells an
		// operator with a running fleet that they have none, which is the
		// reassuring-direction failure this codebase keeps paying for.
		//
		// It happened: a daemon restarted mid-update served an empty list for a
		// moment. listMsg applies a successful reply and clears lastError, so the
		// empty array arrived looking exactly like a fresh install — first-run
		// prompt, no error, two islands still running on the host. The operator
		// reasonably read it as having lost everything.
		//
		// The overview is the cross-check we already have. Say the two disagree.
		if m.overview != nil && m.overview.TotalIslands > 0 {
			return styleWaiting.Render(fmt.Sprintf(
				"⚠ the daemon reports %d island(s) but returned none",
				m.overview.TotalIslands)) + "\n\n" +
				styleMuted.Render("Nothing has been deleted — this is the LIST that came back empty,\n"+
					"not your fleet. It usually means the daemon restarted mid-request\n"+
					"(an update), and the next poll normally fixes it.\n\n"+
					"If it persists: `dejima ls` from a terminal reads the same API, and\n"+
					"`dejima doctor` checks the daemon."), -1
		}
		// First-run: no islands yet. The "+ new island" row is already selected
		// (visibleRows always ends with it), so Enter creates one — but say so,
		// since a bare empty pane gave no hint that the TUI itself can set one up
		// (people were told to quit and use the CLI). Make it an obvious prompt.
		// Render it as a SELECTED row, not a heading. The row genuinely is
		// selected — Enter already worked — but with no ▶ and no highlight it
		// read as decoration, so people didn't know it was the thing to press.
		body := styleFirstRun.Render("▶ + Set up your first island") + "\n\n" +
			styleAccent.Render("Press ⏎ to start") + styleMuted.Render(" — you'll pick a source: a local repo, a git URL,\nor browse your GitHub repos. (`n` or `+` opens this anytime.)")
		// Nudge missing Claude creds before the first island, so a claude-code
		// agent doesn't start unauthenticated and fail at first attach.
		//
		// CLAUDE-CODE ONLY. This used to say "claude-code/codex agents start
		// authenticated", which is false: `dejima auth push` pushes a CLAUDE
		// session (agentcreds.LoadClaude — that is the only thing the package
		// loads), and codex is OpenAI. A Claude session does not authenticate it.
		//
		// A wrong sentence about credentials, on the first screen a new operator
		// sees, is worse than no sentence: someone who ran auth push and then
		// added a codex agent would believe it was set up and meet the failure at
		// first attach, with the one surface that mentioned it having told them
		// otherwise. Codex signs in on its own, into its own state dir.
		if m.setupChecked && !m.claudeSeeded {
			// AN OFFER, NOT A WARNING.
			//
			// This was a ⚠ on the empty-state screen, shown BEFORE any agent is
			// chosen — so it presented an optional convenience as a missing
			// prerequisite, to people who may be about to use a provider key or a
			// shell agent and need none of it. Seeding is a shortcut: without it
			// you attach once and log in inside the island.
			//
			// It also says ONE ACCOUNT, EVERY ISLAND, because that is the part
			// worth knowing and the part nobody could have guessed: the credential
			// lives on the daemon, not in an island, so it is seeded once and
			// every island created afterwards inherits it.
			body += "\n\n" + styleAccent.Render("[L] Set up Claude for every island") +
				styleMuted.Render("  (recommended)") +
				styleMuted.Render("\n  Copies this machine's Claude login to the server, once. Every island\n"+
					"  created afterwards starts authenticated — you never log in per island.\n"+
					"  Optional: skip it and log in inside an island, or set a provider key\n"+
					"  instead ("+styleAccent.Render("s")+" → Provider keys).")
		}
		return body, -1
	}

	byName := make(map[string]api.IslandInfo, len(m.islands))
	for _, isl := range m.islands {
		byName[isl.Name] = isl
	}

	var b strings.Builder
	b.WriteString(styleHeader.Render("Islands"))
	b.WriteString("\n\n")
	selLine := -1
	lastRepo := "\x00" // sentinel so the first group always prints its header
	for i, row := range m.visibleRows() {
		// Grouped view: a muted repo header before each repo group's first island.
		// Injected like the Host header — an extra line that doesn't consume a row
		// index, so the cursor mapping is unaffected.
		if m.grouped && row.kind == rowIsland {
			if isl, ok := byName[row.island]; ok && isl.Repo != lastRepo {
				label := isl.Repo
				if label == "" {
					label = "(no repo)"
				}
				b.WriteString(styleMuted.Render("◇ "+shortenRepo(label)) + "\n")
				lastRepo = isl.Repo
			}
		}
		var line string
		switch row.kind {
		case rowNewIsland:
			line = styleAccent.Render("+ new island")
		case rowAddAgent:
			// Agent rows above branch (├); the secrets row below now caps the group.
			line = "   " + styleMuted.Render("└ + add agent")
		case rowSecrets:
			// Always shown, so the feature is discoverable without knowing a
			// keybinding — the count tells an operator at a glance whether this
			// island has any. Left-aligned with the "+ add agent" affordance (no
			// tree connector): it's a sibling island-level action, not a child of it.
			isl := byName[row.island]
			label := glyphSecrets + " secrets"
			if n := isl.SecretsCount; n > 0 {
				label = fmt.Sprintf("%s secrets (%d)", glyphSecrets, n)
			}
			line = "   " + styleMuted.Render(label)
		case rowAgent:
			isl := byName[row.island]
			a := agentByID(isl, row.agentID)
			if row.depth > 0 {
				// An agent-spawned sub-agent: indent under its spawner and render it
				// dim/italic with an ephemeral marker, so it reads as subordinate and
				// transient rather than a peer of the island's own agents.
				indent := "   " + strings.Repeat("  ", row.depth)
				line = indent + styleMuted.Render("└ ") + subAgentRowText(a)
			} else {
				line = "   " + styleMuted.Render("├ ") + agentRowText(a, labelIsAmbiguous(isl.Agents, a), width)
			}
		default: // rowIsland
			isl, ok := byName[row.island]
			if !ok {
				continue
			}
			caret := "▸"
			if m.islandExpanded(isl) {
				caret = "▾"
			}
			// Sized from the pane, not pinned at 14 — see tui_namecol.go for why
			// widening it unconditionally would have eaten the status column.
			nameW := nameColumnWidth(width)
			label := truncate(islandDisplay(isl), nameW)
			if len(isl.Agents) > 1 {
				label = truncate(islandDisplay(isl), nameColumnAgentCountWidth(width)) +
					fmt.Sprintf(" (%d)", len(isl.Agents))
			}
			// Per-island visual identity: a stable color+glyph (idStyle/idGlyph)
			// marks the island and tints its name, so it and its agent group stand
			// out. The state glyph (glyphFor) keeps its own status color.
			idStyle, idGlyph := islandVisual(isl)
			line = fmt.Sprintf("%s %s %s  %s  %s",
				caret, glyphFor(isl), idStyle.Render(idGlyph),
				idStyle.Render(fmt.Sprintf("%-*s", nameW, label)),
				shortStatus(isl, m.dirtyOps[isl.Name]))
			// In the all-islands lens, tag each row with its owner so the host owner
			// can tell whose island is whose. Omitted in the your-islands lens (they're
			// all yours) and when the daemon reports no owner.
			if m.ownerLens == lensAll && isl.Owner != "" {
				line += "  " + styleMuted.Render("@"+isl.Owner)
			}
		}
		if i == m.selected {
			// selLine is recorded whether or not this row is highlighted — it drives
			// the viewport window, so dropping it while the band has focus would
			// scroll the list out from under the cursor and back when focus returns.
			selLine = strings.Count(b.String(), "\n") // line index this row will occupy
			if m.bandFocused {
				// The host-terminal band owns the keys right now and draws its OWN
				// highlighted row. Two highlighted lines on one screen is two claims
				// about where the next keystroke lands, and only one of them is true.
				// The cursor stays — hollow and muted — so the operator can still see
				// where they were when [/] hands the keys back: position without a
				// claim.
				//
				// Hollow rather than merely dimmed, because dimming is a COLOR
				// difference and this has to survive a screenshot, a no-color
				// terminal, and a test harness (lipgloss renders bare under the Ascii
				// profile, so a color-only distinction is one no test can see).
				line = styleMuted.Render(cursorBlurred) + " " + line
			} else {
				line = styleSelected.Render(cursorFocused + " " + line)
			}
		} else {
			line = "  " + line
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	// Clip each row to the pane width instead of letting lipgloss wrap it — a
	// wrapped agent row spills onto a second line, shreds the tree, and (worse)
	// throws off the selLine→viewport math below. MaxWidth is ANSI-aware, so the
	// embedded colors survive, and truncation never changes the line count, so
	// selLine stays valid.
	out := b.String()
	if width > 0 {
		out = lipgloss.NewStyle().MaxWidth(width).Render(out)
	}
	return out, selLine
}

// agentByID finds an agent within an island, or returns a zero value.
func agentByID(isl api.IslandInfo, id string) api.AgentInfo {
	for _, a := range isl.Agents {
		if a.ID == id {
			return a
		}
	}
	return api.AgentInfo{ID: id}
}

// Agent kind glyphs. Shape encodes what the agent *is* (stable identity);
// color (see agentGlyph) encodes how it's *doing* (state). Islands keep their
// own lifecycle glyphs (glyphFor) — these are for the indented agent rows.
const (
	glyphTerminal = "❯" // a plain shell/terminal you type into
	glyphAgent    = "◆" // an AI agent you attach to (claude-code, codex, …)
	glyphHeadless = "■" // headless agent — supervised background process, logs only

	// glyphSecrets marks the per-island secrets row: U+26B7, a monochrome
	// boxless key symbol.
	//
	// NOT the padlock emoji (U+1F512). Emoji are East Asian WIDE — the terminal
	// draws two cells — but lipgloss/wcwidth count the text-presentation form as
	// one. That one-cell disagreement wraps the row, and Bubble Tea's diff
	// renderer (which counts newlines, not display width) then leaves the
	// wrapped remainder on screen: the whole view duplicates on every repaint.
	// The VARIATION SELECTOR-15 trick suppressed the colour but not the width,
	// so it kept the bug. A text-default symbol that measures as one cell
	// everywhere is the only safe kind here — like ◆/■/❯ above.
	glyphSecrets = "⚷"
)

// agentTypeShell mirrors handlers.Shell — the plain-terminal agent type. Kept as
// a local const so the TUI doesn't import internal/handlers for one string.
const agentTypeShell = "shell"

// agentStatus normalizes an agent's last emitted signal (AgentState.Latest),
// credential readiness (AuthState), session liveness (State), and any
// orchestration Error into one legible, colored word. It is the single source
// of truth for agent state across the UI — the row signal, the glyph color
// (agentGlyph), and the detail panel all read from it, so the word and the
// color can never disagree. "needs you" is the one call-to-action state,
// rendered bold (styleNeedsYou) so it pops out of a fleet of quiet agents.
//
// State and Restarts are probed only for the detail view (agentInfos live=true);
// in the island list they're empty. So liveness words (working/idle/stopped/
// crash-loop) appear only once State is known — in the list we degrade to the
// shim signal (needs you / done / error / no model key), and otherwise return
// "" with a muted style, matching the list's "state not probed" reality. An
// empty word means the row shows no state token and the glyph stays neutral.
func agentStatus(a api.AgentInfo) (string, lipgloss.Style) {
	latest := ""
	if a.AgentState != nil {
		latest = a.AgentState.Latest
	}
	switch {
	case a.Error != "" || latest == "error":
		return "error", styleErrored
	case a.State == "exited":
		return "exited", styleErrored // session alive but the agent process died
	case latest == "waiting-for-input":
		return "needs you", styleNeedsYou
	case a.AuthState == "missing-provider-auth":
		return "no model key", styleWaiting // will fail at first task — flag it
	case a.State == "running" && a.Restarts >= 3:
		return "crash-loop", styleWaiting // supervised but crash-looping (e.g. OOM)
	case a.State == "stopped":
		return "stopped", styleHibernate
	case a.State == "running" && latest == "task-complete":
		return "idle", styleHibernate
	case a.State == "running":
		return "working", styleRunning
	case latest == "task-complete":
		return "done", styleHibernate // list view: liveness unknown, last signal was done
	default:
		return "", styleHibernate // unknown (list, no signal yet) — neutral glyph, no word
	}
}

// agentGlyph renders an agent's kind glyph colored by its state: the shape says
// terminal vs AI-agent vs headless (stable identity); the color comes from
// agentStatus, so the glyph and the row's state word always agree.
func agentGlyph(a api.AgentInfo) string {
	g := glyphAgent // attachable AI agents (claude-code, codex, custom interactive)
	switch {
	case a.Type == agentTypeShell:
		g = glyphTerminal // a plain shell you type into
	case !a.Attachable:
		g = glyphHeadless // background process
	}
	_, style := agentStatus(a)
	return style.Render(g)
}

// agentDisplayName is the human-facing name for an agent: its label by default,
// the id appended ("label (id)") only when --ids/DEJIMA_SHOW_IDS is on, and the
// bare id when there's no label. Delegates to the shared agentDisplay helper so
// the TUI honors the same names-only-unless-asked reveal toggle as the CLI (the
// `#` key flips it live; see handleKey). Every agent surface in the TUI resolves
// through here, so this is the single place that governs id visibility.
func agentDisplayName(a api.AgentInfo) string {
	return agentDisplay(a.Label, a.ID)
}

// agentTypeMeta is what the muted meta column leads with: the MODEL when we know
// which one is answering, and the framework otherwise.
//
// The model is the more useful of the two and costs no extra width —
// `claude-opus-5` against `claude-code` — because it already says which
// framework it is. "claude-code" told the operator what they chose when they
// created the agent, which is the one thing they cannot have forgotten; which
// model is actually serving the session is the thing that changes under them,
// on a subscription tier flip or an in-session `/model`.
//
// Falls back to the framework's own name rather than to an empty column, so a
// row is never blank while an agent is between its first turn and its first
// usage report.
func agentTypeMeta(a api.AgentInfo) string {
	if m := agentReportedModel(a); m != "" {
		return m
	}
	return agentFrameworkLabel(a.Type)
}

// agentReportedModel is the model id an agent REPORTED using, else the one
// Dejima CONFIGURED for it — in that order, because a report is an observation
// of what ran and the configured value is only ever an intent. They disagree
// whenever an operator changes model mid-session, and the observation is the one
// that answers "what is this costing me right now".
func agentReportedModel(a api.AgentInfo) string {
	if a.Usage != nil && a.Usage.Model != "" {
		return a.Usage.Model
	}
	return a.Model
}

// agentFrameworkLabel shortens a handler id for DISPLAY only. The id stays
// `claude-code` everywhere it is a handle — the registry key, DEJIMA_LAUNCH
// comparisons, start.sh's case arms, `dejima agent add --type`, the detail
// pane's `type:` row — because renaming a handle to read nicely is how a
// display string ends up being compared against a config value.
func agentFrameworkLabel(t string) string {
	if t == "claude-code" {
		return "Claude"
	}
	return t
}

// agentDisplayIn resolves an agent id to its display name (label, else id)
// within an island the operator can see — for surfaces that carry a bare id
// (e.g. the action-gate queue's from_agent/to_agent). Falls back to the id when
// the island/agent isn't in the local roster. id stays the addressing handle;
// this is display only.
func (m tuiModel) agentDisplayIn(island, agentID string) string {
	if agentID == "" {
		return ""
	}
	if isl, ok := m.islandByName(island); ok {
		for _, a := range isl.Agents {
			if a.ID == agentID {
				return agentDisplayName(a)
			}
		}
	}
	return agentID
}

// terminalRowText renders one host-terminal row: terminal glyph, name (label or
// id), and the muted id handle.
func terminalRowText(t hostterm.Terminal) string {
	name := t.Label
	if name == "" {
		name = t.ID
	}
	return fmt.Sprintf("%s %-14s %s", glyphTerminal, truncate(name, 14), styleMuted.Render(t.ID))
}

// bandRowCount is the number of selectable rows in the expanded band: one per
// terminal, plus the trailing "+ new terminal" affordance.
func (m tuiModel) bandRowCount() int { return len(m.terminals) + 1 }

// renderBand draws the pinned host-terminal band that sits above the island
// list, and returns it with its height in lines (0 when host terminals are off,
// so the caller adds no rows). Collapsed it's a single summary line; focused it
// expands to the terminal list + a "+ new terminal" row, with bandSel
// highlighted. Rows are clipped (never wrapped) to width, like the island list.
func (m tuiModel) renderBand(width int) (string, int) {
	if !m.hostTerminalsAvailable() {
		return "", 0
	}
	n := len(m.terminals)
	clip := func(s string) string {
		if width > 0 {
			return lipgloss.NewStyle().MaxWidth(width).Render(s)
		}
		return s
	}

	if !m.bandExpanded {
		dot := styleMuted.Render("○")
		count := "no terminals"
		if n > 0 {
			dot = styleRunning.Render("●")
			s := ""
			if n != 1 {
				s = "s"
			}
			count = fmt.Sprintf("%d terminal%s", n, s)
		}
		// The key sits next to the arrow rather than trailing the line. It is
		// the only affordance on this band, and at the far right it read as an
		// afterthought on a row whose whole purpose is "press this".
		line := fmt.Sprintf("%s %s %s %s %s",
			styleHeader.Render("▸ [/] Host"), dot, styleMuted.Render(count),
			styleMuted.Render("· not contained"), styleMuted.Render("· expand"))
		return clip(line), 1
	}

	var b strings.Builder
	// Header carries the action hints inline (rather than a separate footer line)
	// so the pinned band stays compact: ⏎ attach · d delete · / close.
	b.WriteString(styleHeader.Render("▾ [/] Host terminals") + " " +
		styleMuted.Render("· not contained") + "   " +
		styleMuted.Render("⏎ open · d delete · / collapse") + "\n")
	for i, t := range m.terminals {
		line := "  " + terminalRowText(t)
		if i == m.bandSel {
			line = styleSelected.Render("▶ " + terminalRowText(t))
		}
		b.WriteString(clip(line) + "\n")
	}
	newRow := "  " + styleMuted.Render("+ new terminal")
	if m.bandSel == n {
		newRow = styleSelected.Render("▶ + new terminal")
	}
	b.WriteString(clip(newRow))
	// height = header + n terminal rows + the new-terminal row
	return b.String(), n + 2
}

// bandKey drives the focused host-terminal band: navigate the terminals + the
// "+ new terminal" row, attach (⏎), create, delete (d/del), and collapse
// (/ · esc · backtick). `/` toggles the band both ways — the same key that
// opened it closes it, matching the "[/] collapse" hint. Reuses the same
// commands as the old inline Host rows, so terminal behavior is unchanged.
func (m tuiModel) bandKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	n := len(m.terminals)
	collapse := func() (tea.Model, tea.Cmd) {
		m.bandExpanded, m.bandFocused = false, false
		return m, nil
	}
	switch msg.String() {
	case "esc", "ctrl+[", "/", "`", "left", "q":
		return collapse()
	case "j", "down":
		if m.bandSel < m.bandRowCount()-1 {
			m.bandSel++
		}
		return m, nil
	case "k", "up":
		if m.bandSel > 0 {
			m.bandSel--
		}
		return m, nil
	case "g", "home":
		m.bandSel = 0
		return m, nil
	case "G", "end":
		m.bandSel = m.bandRowCount() - 1
		return m, nil
	case "enter", "o":
		if m.bandSel >= n { // the "+ new terminal" row
			return m, m.createTerminalCmd("")
		}
		t := m.terminals[m.bandSel]
		if canOpenNewWindow() {
			// Open the host shell in its own window/tab so it doesn't hijack the
			// dashboard — matching how island shells and agent sessions attach.
			if err := m.openHostTermWindow(t.ID, t.Label); err != nil {
				m.lastError = err.Error()
			}
			return m, nil
		}
		m.connectTerminal = t.ID // no new-window backend: attach in place (resumes live tmux)
		return m, tea.Quit
	case "d", "X", "delete", "backspace":
		// Delete the selected terminal (kills its host tmux session) after a
		// confirm. Not on the "+ new terminal" row. d / Del / X / Backspace all
		// work — whichever the operator reaches for.
		if m.bandSel < n {
			m.confirm = &confirmPrompt{verb: "remove-terminal", agent: m.terminals[m.bandSel].ID}
		}
		return m, nil
	}
	return m, nil
}

// agentRowText renders one agent's list line: kind glyph, name (label, or id
// when unlabeled), a muted meta cluster (type, uptime, a presence dot), then the
// normalized state word (agentStatus), colored to match the glyph. The id isn't
// repeated when a label is present — it stays available in the detail view —
// unless ambiguous is set, meaning another agent in the same island shares this
// display name, in which case the muted id is appended so the two rows aren't
// indistinguishable.
// paneWidth sizes the name column; it comes from the caller so the agent name
// lines up with the island name above it. Both start at column 9 and both get
// nameColumnWidth — see tui_namecol.go.
func agentRowText(a api.AgentInfo, ambiguous bool, paneWidth int) string {
	nameW := nameColumnWidth(paneWidth)
	name := fmt.Sprintf("%-*s", nameW, truncate(agentDisplayName(a), nameW))
	if ambiguous {
		// rare: append the disambiguating id. The trailing columns shift for
		// these rows, which is fine — they're deliberately distinct.
		name = truncate(agentDisplayName(a), nameColumnAgentCountWidth(paneWidth)) + " " + styleMuted.Render(a.ID)
	}
	// Muted meta: the model (or framework — see agentTypeMeta), plus uptime/age
	// unless the session is known to be down. (State is unprobed in the list, so
	// we show age there too; the state word, not this, is what says whether it's
	// actually running.)
	meta := agentTypeMeta(a)
	if a.State != "stopped" && a.State != "exited" && !a.CreatedAt.IsZero() {
		meta += "  up " + timeAgo(a.CreatedAt)
	}
	metaStr := styleMuted.Render(meta)
	if v := attachedIndicator(a.Attached); v != "" {
		metaStr += "  " + v
	}
	// Pin the kind glyph to a fixed 2-cell slot so the name (and the type column
	// after it) line up regardless of the glyph's render width — ◆/■/❯ aren't all
	// one cell in every terminal font, which otherwise nudged headless rows
	// (e.g. openclaw) out of column.
	glyphSlot := lipgloss.NewStyle().Width(2).Render(agentGlyph(a))
	left := fmt.Sprintf("%s%s  %s", glyphSlot, name, metaStr)
	status, statusStyle := agentStatus(a)
	if status == "" {
		return left
	}
	// Align the status word to a fixed column so the states read as a column down
	// the list, regardless of how wide each row's type/uptime/presence meta is.
	// lipgloss.Width measures visible cells (ignores the ANSI in glyph/meta). Rows
	// wider than the column (e.g. a disambiguated name) overflow past it with a
	// minimum 2-space gap rather than colliding — the "within reason" exception.
	pad := agentStatusCol - lipgloss.Width(left)
	if pad < 2 {
		pad = 2
	}
	return left + strings.Repeat(" ", pad) + statusStyle.Render(status)
}

// subAgentRowText renders an agent-spawned sub-agent's list line: dim/italic
// (styleSubAgent) with a plain kind glyph and an "ephemeral" marker, so it reads
// as a transient child rather than a peer agent. Deliberately simpler than
// agentRowText — no status column — since sub-agents are secondary detail; the
// state word still rides along when known.
func subAgentRowText(a api.AgentInfo) string {
	glyph := glyphAgent
	if !a.Attachable {
		glyph = glyphHeadless
	}
	meta := agentTypeMeta(a)
	if a.State != "stopped" && a.State != "exited" && !a.CreatedAt.IsZero() {
		meta += "  up " + timeAgo(a.CreatedAt)
	}
	line := fmt.Sprintf("%s %s  %s", glyph, agentDisplayName(a), meta)
	if a.Ephemeral {
		line += "  · ephemeral"
	}
	if status, _ := agentStatus(a); status != "" {
		line += "  " + status
	}
	return styleSubAgent.Render(line)
}

// agentStatusCol is the visible column the agent state word starts at, sized to
// clear a typical "<type>  up <age>  <presence>" meta (e.g. "claude-code  up
// 40m" + a presence dot). Wider rows overflow gracefully (see agentRowText).
const agentStatusCol = 40

// attachedIndicator renders a compact "someone's driving this" badge — a
// presence dot plus the viewer count when more than one client is attached. It
// stays empty (and silent) when nobody's watching, so a quiet fleet reads
// quiet. The detail panel lists who and for how long; this is the at-a-glance
// cue. Rendered in accent so it's noticeable without competing with the amber
// "needs you" state.
func attachedIndicator(attached []api.PresenceEntry) string {
	switch n := len(attached); n {
	case 0:
		return ""
	case 1:
		return styleAccent.Render("◉")
	default:
		return styleAccent.Render(fmt.Sprintf("◉%d", n))
	}
}

// labelIsAmbiguous reports whether another agent in the same island renders to
// the same display name as a — used to decide whether a row needs its id handle
// appended to stay distinguishable.
func labelIsAmbiguous(agents []api.AgentInfo, a api.AgentInfo) bool {
	name := agentDisplayName(a)
	n := 0
	for _, other := range agents {
		if agentDisplayName(other) == name {
			n++
		}
	}
	return n > 1
}

// width is the detail pane's inner width. It was discarded until the name column
// became width-derived; the agent list at the bottom of this pane uses it so its
// names follow the same rule as the tree's. See tui_namecol.go.
func (m tuiModel) renderDetail(width int) string {
	// The trailing "+ new island" row has no island behind it.
	if m.currentRow().kind == rowNewIsland {
		return styleTitle.Render("+ New island") + "\n\n" +
			styleMuted.Render("Press ⏎ to pick a repo and an agent, then launch.")
	}
	if r := m.currentRow(); r.kind == rowSecrets {
		body := styleTitle.Render(glyphSecrets+" Secrets") + "\n\n" +
			styleMuted.Render("Tokens this island's tools read from the environment —\nEXPO_TOKEN, NPM_TOKEN, API keys.") + "\n\n" +
			styleMuted.Render("Press ⏎ to view, add, or rotate. Values are never shown.") + "\n\n"
		// The caveat belongs where someone decides what to put in, not only in
		// the pane they see afterwards.
		body += styleMuted.Render("Agents in this island can read these. Keeps them out of\nyour repo, and gives one place to rotate and revoke.")
		return body
	}
	if m.currentRow().kind == rowAddAgent {
		return styleTitle.Render("+ Add agent") + "\n\n" +
			styleMuted.Render("Press ⏎ to add an agent to "+styleAccent.Render(m.selectedName())+styleMuted.Render(".\nClaude Code, Codex, a terminal, or a headless command."))
	}
	if m.detail == nil {
		if name := m.selectedName(); name != "" {
			return styleAccent.Render("⏳ loading " + name + "…")
		}
		return styleMuted.Render("select an island")
	}
	d := m.detail
	// When an agent row is selected, show that agent's focused detail.
	if agentID := m.selectedAgent(); agentID != "" {
		return m.renderAgentDetail(d, agentID)
	}
	var b strings.Builder
	b.WriteString(styleTitle.Render(islandDisplay(*d)))
	b.WriteString("\n\n")
	// Show the addressable slug when a title is masking it (CLI addresses by slug).
	if d.Title != "" && d.Title != d.Name {
		b.WriteString(fmt.Sprintf("name:      %s\n", styleMuted.Render(d.Name)))
	}
	b.WriteString(fmt.Sprintf("repo:      %s\n", styleAccent.Render(truncate(d.Repo, 60))))
	if len(d.Agents) > 1 {
		b.WriteString(fmt.Sprintf("agents:    %s\n", styleAccent.Render(fmt.Sprintf("%d", len(d.Agents)))))
	} else {
		b.WriteString(fmt.Sprintf("agent:     %s\n", styleAccent.Render(d.Agent)))
	}
	b.WriteString(fmt.Sprintf("state:     %s\n", coloredStateText(d)))
	// A container running an older image than its tag now points at. Shown HERE
	// and not only in `ls`/`doctor` because this is the pane an operator is
	// looking at when an agent misbehaves, and the stale image is the thing that
	// explains it. Absent (nil) means we could not determine it — say nothing
	// rather than nag about an island that may be current.
	if d.ImageStale != nil && *d.ImageStale {
		b.WriteString("image:     " + styleWaiting.Render(
			"older than the current island image — dejima upgrade "+d.Name) + "\n")
	}
	if d.Owner != "" {
		b.WriteString(fmt.Sprintf("owner:     %s\n", styleMuted.Render(d.Owner)))
	}
	if len(d.Tags) > 0 {
		b.WriteString(fmt.Sprintf("tags:      %s\n", styleMuted.Render(formatTags(d.Tags))))
	}
	if d.Stats != nil {
		memLine := fmt.Sprintf("%s / %s", humanBytes(d.Stats.MemoryUsageBytes), humanBytes(d.Stats.MemoryLimitBytes))
		if pct, ok := memUsagePct(d.Stats); ok {
			if st, flag := nearCapStyle(pct); flag {
				memLine += st.Render(fmt.Sprintf("  %.0f%% ⚠ near cap", pct))
			} else {
				memLine += styleMuted.Render(fmt.Sprintf("  %.0f%%", pct))
			}
		}
		b.WriteString(fmt.Sprintf("memory:    %s\n", memLine))
		cpu := fmt.Sprintf("%.1f%%", d.Stats.CPUPercent)
		if st, flag := nearCapStyle(d.Stats.CPUPercent); flag {
			cpu = st.Render(fmt.Sprintf("%.1f%% ⚠", d.Stats.CPUPercent))
		}
		b.WriteString(fmt.Sprintf("cpu:       %s\n", cpu))
	}
	// Container health (a3 usage #3): only when unhealthy — an OOM kill or a
	// container-level restart is a crash signal distinct from a per-agent restart.
	if h := d.Health; h != nil && (h.OOMKilled || h.RestartCount > 0) {
		hp := []string{}
		if h.OOMKilled {
			hp = append(hp, "OOM-killed")
		}
		if h.RestartCount > 0 {
			hp = append(hp, fmt.Sprintf("%d container restart(s)", h.RestartCount))
		}
		if h.ExitCode != 0 {
			hp = append(hp, fmt.Sprintf("last exit %d", h.ExitCode))
		}
		b.WriteString("health:    " + styleErrored.Render("⚠ "+strings.Join(hp, " · ")) + "\n")
	}
	if d.Disk != nil && d.Disk.TotalBytes > 0 {
		diskLine := fmt.Sprintf("%s (ws %s · home %s)",
			humanBytes(uint64(d.Disk.TotalBytes)), humanBytes(uint64(d.Disk.WorkspaceBytes)),
			humanBytes(uint64(d.Disk.HomeBytes)))
		// %-of-cap when a disk cap is configured (resources.disk, e.g. "20G").
		if d.Resources != nil {
			if cap, ok := parseCapBytes(d.Resources.Disk); ok {
				pct := float64(d.Disk.TotalBytes) / float64(cap) * 100
				if st, flag := nearCapStyle(pct); flag {
					diskLine += st.Render(fmt.Sprintf("  %.0f%% ⚠ near cap", pct))
				} else {
					diskLine += styleMuted.Render(fmt.Sprintf("  %.0f%% of %s", pct, d.Resources.Disk))
				}
			}
		}
		b.WriteString(fmt.Sprintf("disk:      %s\n", diskLine))
	}
	if r := d.Resources; r != nil {
		// Lead with OOM priority (the meaningful knob); show a memory cap only when
		// one is actually set — "unlimited" is the default and just adds noise.
		line := "priority " + oomTierLabel(r.OOMPriority)
		if r.Memory != "" {
			line += " · mem cap " + r.Memory
		}
		b.WriteString(fmt.Sprintf("limits:    %s   %s\n", line, styleMuted.Render("(m → Resources…)")))
	}
	if d.AgentState != nil {
		b.WriteString(fmt.Sprintf("agent:     %s (%s ago)\n",
			d.AgentState.Latest, time.Since(d.AgentState.UpdatedAt).Round(time.Second)))
	}
	if d.Git != nil {
		clean := "dirty"
		if d.Git.Clean {
			clean = "clean"
		}
		s := fmt.Sprintf("git:       %s · %s", d.Git.Branch, clean)
		if !d.Git.Clean {
			s += fmt.Sprintf(" (%d files)", d.Git.DirtyFiles)
		}
		if d.Git.Ahead > 0 {
			s += fmt.Sprintf(" · %d ahead", d.Git.Ahead)
		}
		if d.Git.Behind > 0 {
			s += fmt.Sprintf(" · %d behind", d.Git.Behind)
		}
		b.WriteString(s + "\n")
	}
	if len(d.Attached) > 0 {
		labels := make([]string, 0, len(d.Attached))
		for _, a := range d.Attached {
			labels = append(labels, a.Label)
		}
		b.WriteString("attached:  " + strings.Join(labels, ", ") + "\n")
	}
	// SSH connect info — shown when the daemon's SSH-façade is enabled. The host
	// is resolved once per overview refresh (see overviewMsg); editor setup is a
	// one-liner via `dejima ssh config`.
	if m.overview != nil && m.overview.SSHAddr != "" && m.sshHost != "" {
		b.WriteString(fmt.Sprintf("ssh:       %s  (%s@%s -p %s)\n",
			styleAccent.Render("dejima-"+d.Name), d.Name, m.sshHost, m.sshPort))
	}
	// Crash health — only worth showing when something's wrong.
	if h := d.Health; h != nil && (h.OOMKilled || h.RestartCount > 0) {
		var warn string
		if h.OOMKilled {
			warn = "OOM-killed (hit memory cap)"
		}
		if h.RestartCount > 0 {
			if warn != "" {
				warn += " · "
			}
			warn += fmt.Sprintf("%d restart(s)", h.RestartCount)
		}
		b.WriteString("health:    " + styleErrored.Render(warn) + "\n")
	}

	if len(d.Agents) > 1 {
		b.WriteString("\n")
		b.WriteString(styleHeader.Render("Agents"))
		b.WriteString("\n")
		for _, a := range d.Agents {
			// The detail pane's own width, not the list's. Its rows have a shorter
			// prefix so this is slightly conservative — names truncate a little
			// earlier here than they strictly must — which costs nothing and keeps
			// one rule for both panes rather than a second constant to drift.
			b.WriteString("  " + agentRowText(a, labelIsAmbiguous(d.Agents, a), width) + "\n")
		}
		b.WriteString(styleMuted.Render("  [+] add   [X] remove (on an agent)") + "\n")
	}

	renderRecent(&b, m.events_)
	return b.String()
}

// renderAgentDetail shows one agent's focused view within its island.
func (m tuiModel) renderAgentDetail(d *api.IslandInfo, agentID string) string {
	a := agentByID(*d, agentID)
	var b strings.Builder
	b.WriteString(styleTitle.Render(d.Name + " / " + agentDisplayName(a)))
	b.WriteString("\n\n")
	// id is the addressing handle (connect island/a2, branch agent/a2, worktree
	// .agents/a2); the label/type leads in the title above.
	b.WriteString(fmt.Sprintf("id:        %s\n", styleMuted.Render(a.ID)))
	b.WriteString(fmt.Sprintf("type:      %s\n", styleAccent.Render(a.Type)))
	// The model, with its PROVENANCE, because the two sources mean different
	// things and the difference is invisible in the value. "reported" is what the
	// agent said it used on its last turn; "configured" is the target Dejima set
	// for it and no confirmation that anything ran on it.
	if mdl := agentReportedModel(a); mdl != "" {
		prov := "configured"
		if a.Usage != nil && a.Usage.Model != "" {
			prov = "reported"
		}
		b.WriteString(fmt.Sprintf("model:     %s %s\n", styleAccent.Render(mdl), styleMuted.Render("("+prov+")")))
	}
	kind := "terminal — attachable"
	if !a.Attachable {
		kind = "headless — background process, logs only"
	}
	b.WriteString(fmt.Sprintf("kind:      %s %s\n", agentGlyph(a), styleMuted.Render(kind)))
	// Gateway agents (OpenClaw/Letta/Goose) have a web UI. Say so on the detail
	// pane — and, when the façade that reaches it is off, that ⏎ shows the setup
	// — so the requirement is learned by landing here, not only by a failed Enter.
	if _, isGW := m.agentGatewayPort(d.Name, agentID); isGW {
		if m.overview != nil && m.overview.SSHAddr != "" {
			b.WriteString("ui:        " + styleMuted.Render("web console — ⏎ opens it in your browser") + "\n")
		} else {
			b.WriteString("ui:        " + styleWaiting.Render("web console — needs the SSH façade; ⏎ for setup steps") + "\n")
		}
	}
	if sw, ss := agentStatus(a); sw != "" {
		b.WriteString(fmt.Sprintf("state:     %s\n", ss.Render(sw)))
	}
	state := a.State
	switch a.State {
	case "":
		state = "—"
	case "exited":
		state = styleErrored.Render("exited — agent process died (shell prompt remains)")
	}
	b.WriteString(fmt.Sprintf("session:   %s\n", state))
	// A dead agent in an island running an old image is almost always the old
	// image: agents share the island's ONE container, so the binary they launch
	// is whatever that image installed. Saying so here is what stops the next
	// hour going into deleting and re-adding the agent — which cannot work, for
	// exactly that reason, and looks like the obvious thing to try.
	if a.State == "exited" && d.ImageStale != nil && *d.ImageStale {
		b.WriteString("           " + styleWaiting.Render(
			"this island runs an older image, so its agent binaries are the old "+
				"ones — dejima upgrade "+d.Name) + "\n")
	}
	if a.Restarts > 0 {
		note := fmt.Sprintf("%d (supervised — auto-restarts on crash)", a.Restarts)
		if a.Restarts >= 3 {
			note = styleWaiting.Render(fmt.Sprintf("%d ⚠ crash-looping — check logs (likely OOM)", a.Restarts))
		}
		b.WriteString(fmt.Sprintf("restarts:  %s\n", note))
	}
	if !a.CreatedAt.IsZero() {
		b.WriteString(fmt.Sprintf("uptime:    %s\n", humanDuration(time.Since(a.CreatedAt))))
	}
	if a.Branch != "" {
		b.WriteString(fmt.Sprintf("branch:    %s\n", a.Branch))
	}
	if a.Worktree != "" {
		b.WriteString(fmt.Sprintf("worktree:  %s\n", truncate(a.Worktree, 50)))
	}
	if a.AgentState != nil && a.AgentState.Latest != "" {
		b.WriteString(fmt.Sprintf("activity:  %s (%s ago)\n",
			a.AgentState.Latest, time.Since(a.AgentState.UpdatedAt).Round(time.Second)))
	}
	if a.Model != "" {
		b.WriteString(fmt.Sprintf("model:     %s\n", a.Model))
	}
	if a.AuthState == "missing-provider-auth" {
		prov := a.Provider
		if prov == "" {
			prov = "a provider"
		}
		b.WriteString("auth:      " + styleWaiting.Render("⚠ no API key for "+prov+" — press [v] to set the model + key") + "\n")
	}
	// Token/cost (a3 usage #1 [second]) — agent-reported, so present only for
	// adapters that report it (Claude Code today). cost_usd is hidden for an
	// unpriced model. "n/a" only for an AI agent that COULD report but hasn't —
	// never for types that don't, so we don't imply uniform coverage.
	switch {
	case a.Usage != nil:
		u := a.Usage
		line := fmt.Sprintf("%s tokens (in %s · out %s)", humanCount(u.TotalTokens), humanCount(u.InputTokens), humanCount(u.OutputTokens))
		if u.CostUSD != nil {
			line += fmt.Sprintf(" · $%.2f", *u.CostUSD)
		}
		b.WriteString(fmt.Sprintf("usage:     %s %s\n", line, styleMuted.Render("("+u.Source+" · "+timeAgo(u.AsOf)+" ago)")))
	case a.Type == "claude-code":
		b.WriteString("usage:     " + styleMuted.Render("n/a — no usage reported yet") + "\n")
	}
	if a.Error != "" {
		// EVERY LINE, not truncate(…, 50). An orchestration error is the one field
		// here that carries a REMEDY — a broken agent binary reports the command
		// that fixes it — and 50 characters cuts that off before the verb. The
		// façade guidance failed exactly this way in the footer; same lesson, and
		// this pane has the room the footer does not.
		for i, ln := range agentErrorLines(a.Error) {
			label := "error:     "
			if i > 0 {
				label = "           "
			}
			b.WriteString(label + styleErrored.Render(ln) + "\n")
		}
	}
	if len(a.Attached) > 0 {
		// Per agent we show who's attached and for how long (island view omits the
		// duration); JoinedAt comes from the presence snapshot.
		parts := make([]string, 0, len(a.Attached))
		for _, c := range a.Attached {
			parts = append(parts, fmt.Sprintf("%s (%s)", c.Label, timeAgo(c.JoinedAt)))
		}
		b.WriteString("attached:  " + strings.Join(parts, ", ") + "\n")
	}
	// Recent timeline for just this agent, filtered from the island event log.
	renderRecent(&b, eventsForAgent(m.events_, a.ID))
	b.WriteString("\n")
	open := "[⏎] attach"
	if !a.Attachable {
		open = "[⏎] logs (headless — no attach surface)"
	}
	b.WriteString(styleMuted.Render(open + "   [X] remove   [+] add another"))
	return b.String()
}

func (m tuiModel) renderFooter() string {
	// Substrate-health strip on its own line, then two key-hint lines below it
	// (global commands, then island lifecycle), right-aligned to a shared edge.
	// The strip used to share line one with the global commands, which collided
	// on narrow terminals — giving it its own row keeps both readable.
	// Row 1: the primary "open something" actions. Row 2: settings + the ⏎ action
	// menu (which holds the per-row lifecycle/setup actions — hibernate, reset,
	// purge, rename, ssh setup, …) + globals. Those keys still work directly;
	// they're listed in the ⏎ menu and in [?] help.
	term := ""
	if m.hostTerminalsAvailable() {
		term = "   [/] host terminal"
	}
	keys1 := "[⏎] open agent(s)   [>] island shell" + term
	keys2 := "[s] settings   [H] server   [space] expand   [?] help   [q] quit"
	left := m.renderFooterLeft()
	pad1 := m.width - lipgloss.Width(keys1) - 2
	if pad1 < 1 {
		pad1 = 1
	}
	pad2 := m.width - lipgloss.Width(keys2) - 2
	if pad2 < 1 {
		pad2 = 1
	}
	keys1r := styleFooter.Render(keys1)
	// Row 1 carries a rotating help tip on the LEFT (a "did you know" nudge — e.g.
	// voice dictation for new users), with the key hints staying right-aligned.
	row1 := strings.Repeat(" ", pad1) + keys1r
	if tip := m.footerTipText(); tip != "" {
		if avail := m.width - lipgloss.Width(keys1) - 3; avail >= 24 {
			tipStr := styleMuted.Render(truncate(tip, avail))
			gap := m.width - lipgloss.Width(tipStr) - lipgloss.Width(keys1) - 2
			if gap < 1 {
				gap = 1
			}
			row1 = " " + tipStr + strings.Repeat(" ", gap) + keys1r
		}
	}
	return " " + left + "\n" +
		row1 + "\n" +
		strings.Repeat(" ", pad2) + styleFooter.Render(keys2) + " "
}

// renderFooterLeft assembles the substrate-health strip + island totals (or
// the last error if the daemon has gone unreachable).
func (m tuiModel) renderFooterLeft() string {
	if m.lastError != "" {
		return styleErrored.Render("⚠ " + truncate(m.lastError, 60))
	}
	if m.lastNotice != "" {
		return styleRunning.Render("✓ " + truncate(m.lastNotice, 76))
	}
	o := m.overview
	if o == nil {
		// Muted grey reads as "nothing here", which is exactly wrong while the
		// daemon is being queried — the accent says something is happening.
		return styleAccent.Render("⏳ loading…")
	}
	dockerGlyph := healthGlyph(o.DockerReachable)
	imagePart := healthGlyph(o.IslandImagePresent) + " " + styleMuted.Render("image")
	switch {
	case m.building:
		imagePart = styleWaiting.Render("⏳ image building…")
	case !o.IslandImagePresent:
		imagePart = styleWaiting.Render("✗ image missing — press b to build")
	}
	parts := []string{
		dockerGlyph + " " + styleMuted.Render("docker"),
		imagePart,
		styleMuted.Render(fmt.Sprintf("%d islands · %d running · %d hibernated",
			o.TotalIslands, o.Running, o.Hibernated)),
	}
	if o.MemoryUsageBytes > 0 {
		parts = append(parts, styleMuted.Render(humanBytes(o.MemoryUsageBytes)))
	}
	if o.WebhookCount > 0 {
		parts = append(parts, styleMuted.Render(fmt.Sprintf("%d webhook(s)", o.WebhookCount)))
	}
	if m.skew != "" {
		parts = append(parts, styleWaiting.Render("⚠ "+truncate(m.skew, 70)))
	}
	return strings.Join(parts, styleMuted.Render(" · "))
}

// renderHelp draws the help overlay: every key, grouped into flat, always-visible
// sections (Island / Team / Server / TUI) — nothing hidden behind a toggle, so a
// control like [I] invite is discoverable straight from `?`.
// capitalizeFirst upper-cases the first letter of a help description so the line
// leads with a capital for skimming, leaving symbol-first rows (⏎, ↑/↓) alone.
func capitalizeFirst(s string) string {
	// Capitalize a leading lowercase ASCII letter; leave already-capitalized text
	// and a leading symbol/space untouched.
	if s != "" && s[0] >= 'a' && s[0] <= 'z' {
		return string(s[0]-32) + s[1:]
	}
	return s
}

func (m tuiModel) renderHelp() string {
	var b strings.Builder
	b.WriteString(styleTitle.Render("Dejima — how to use it"))
	b.WriteString("\n\n")

	// The overlay renders into a bordered, single-padded pane spanning the width,
	// so the usable content is m.width - 4 (2 border + 2 padding). Truncate every
	// row to that so a narrow terminal clips with an … instead of wrapping — a wrap
	// would desync the scroll window's line accounting. Floor keeps it sane before
	// the first resize.
	contentW := m.width - 4
	if contentW < 24 {
		contentW = 24
	}

	sec := func(title string, rows [][2]string) {
		b.WriteString(styleHeader.Render(truncateDisplay(title, contentW)))
		b.WriteString("\n")
		for _, kv := range rows {
			key := runewidth.FillRight(kv[0], 9)          // display-width padding (bytes ≠ cols for ⏎/↑↓)
			prefixW := 2 + runewidth.StringWidth(key) + 2 // "  " + key + "  "
			desc := truncateDisplay(capitalizeFirst(kv[1]), contentW-prefixW)
			b.WriteString(fmt.Sprintf("  %s  %s\n", styleAccent.Render(key), styleMuted.Render(desc)))
		}
		b.WriteString("\n")
	}

	sec("Island controls", [][2]string{
		{"n", "new island — pick a repo (or paste a URL), choose an agent, launch"},
		{"⏎ / o", "island → opens all its agents (each in a tab); agent → its session; headless → its logs"},
		{">", "open a shell at /workspace inside the highlighted island (contained)"},
		{"space ←/→", "expand an island to its agents, the + add-agent row, and headless logs"},
		{"E", "expand / collapse all islands at once"},
		{"+", "add an agent — Claude Code, Codex, a terminal, or a headless command"},
		{"X", "remove the highlighted agent (the island can run with zero agents)"},
		{"e", "rename — island display title, or relabel an agent (cosmetic; the slug/id stay)"},
		{"v", "set an agent's LLM provider / model / key (key-requiring types)"},
		{"[ ]", "reorder the highlighted agent within its island (move up / down)"},
		{"a", "attach here — replaces the dashboard with the agent"},
		{"s", "settings for the highlighted row — island or agent (attach, restart, model, grants, rename, hibernate, purge…); a nav button links up to global Dejima settings"},
		{"c", "open the island in your editor over SSH, straight at /workspace"},
		{"h", "hibernate — stop the container, keep all data"},
		{"w", "wake a hibernated island"},
		{"r", "ERASE agent memory island-wide — every conversation + every tool login; workspace kept. To pick up a new secret you want Restart, on the agent's [s] menu"},
		{"d", "purge — destroy the island and its volumes — confirms first"},
	})

	sec("Team controls", [][2]string{
		{"I", "invite a teammate — mint a role/owner-scoped token + copyable invite; list/revoke (owner-only)"},
		{"O", "owner lens — your islands (default) vs all islands on the daemon"},
		{"%", "host utilization — shared totals across all islands (no names)"},
		{"T", "grants — what the highlighted island can reach (Port · MCP · links · caps)"},
		{"P", "Port scopes — brokered host-file grants (add/revoke; deny-all by default)"},
		{"V", "approvals — review/approve/deny pending cross-island actions (the action gate)"},
		{"A", "audit ledger — chain-verification + recent governance activity"},
	})

	sec("Server controls (the daemon / host)", [][2]string{
		{"H", "server menu — update daemon · set up SSH fleet-wide · build image · refresh"},
		{"u / U", "update Dejima — the client first, then the daemon if needed (daemon update warns + gates: it restarts the daemon, closing all terminals fleet-wide). Also in [H]"},
		{"S / ,", "global Dejima settings — editor · group-by-repo · connection target (which server) · provider keys. Also `s` on empty space, or the top nav button in any row's settings menu"},
		{switchKey, "switch server — saved connections, add/join one, or drop back to the local socket. The same list as Settings → Connection target, one key from the header that names the server you're on"},
		{"/", "host terminals — the pinned band of (uncontained) shells on the daemon host; [t] adds one"},
		{"b", "rebuild the island image on the daemon host — the step BEFORE [s] → Upgrade, which only recreates against the image already there. Also in [H] and in an island's [s] menu"},
		{"R", "refresh now"},
	})

	sec("TUI controls", [][2]string{
		{"↑/↓ j/k", "move between rows   ·   g/G jump to top/bottom"},
		{"PgUp/PgDn", "scroll the detail panel (events, agents) — Ctrl-u/Ctrl-d also work"},
		{"p", "group the island list by repo — multi-agent projects read as one"},
		{"#", "reveal / hide agent ids (names only by default)"},
		{"?", "this help   ·   q quit the dashboard"},
	})

	// Chords that work WHILE attached to an agent — intercepted by `dejima
	// connect` before the agent sees them, so they don't collide with the agent's
	// own keys. Documented here because they're otherwise invisible.
	sec("In an agent session", [][2]string{
		{"Ctrl-V", "paste a clipboard image to the agent (Alt-V too; DEJIMA_PASTE_KEY)"},
		{"Ctrl-]", "attach a local file — type/paste its path, it uploads (DEJIMA_ATTACH_KEY)"},
		{"Ctrl-\\", "summon this dashboard — the session stays alive (when launched from here)"},
		{"Ctrl-b d", "detach — the agent keeps running inside"},
	})

	// Everything above is keybindings — always visible. The rest is REFERENCE
	// (glyph legend + the scriptable CLI), collapsed by default into an [a] More
	// dropdown so the default `?` stays short and never hides a key.
	if !m.helpMore {
		// Terse so it fits a narrow pane (see TestHelpFitsWidth); the section
		// headers above already say what's here, and [a] reveals the rest.
		b.WriteString("\n")
		b.WriteString(styleAccent.Render("[a]") + styleMuted.Render(" more") + "   " +
			styleAccent.Render("[?/esc]") + styleMuted.Render(" close"))
		return b.String()
	}

	b.WriteString("\n")
	b.WriteString(styleAccent.Render("[a]") + styleMuted.Render(" ▾ less"))
	b.WriteString("\n\n")
	para := "An island = a contained workspace that can hold several agents sharing its\ncreds and git. ⏎ on an island opens all its agents (each in its own window); ⏎\non an agent opens just that one; > opens a shell at /workspace (inside the\ncontainer). Expand one with [space], then [+] add agents. Headless agents have\nno screen — ⏎ opens their logs, or a gateway agent's UI (OpenClaw/Letta/Goose)."
	paraLines := strings.Split(para, "\n")
	for i, l := range paraLines {
		paraLines[i] = truncateDisplay(l, contentW)
	}
	b.WriteString(styleMuted.Render(strings.Join(paraLines, "\n")))
	b.WriteString("\n\n")
	// Tips — the full set of the one-liners that rotate in the header.
	b.WriteString(styleHeader.Render(truncateDisplay("Tips", contentW)))
	b.WriteString("\n")
	for _, tip := range dashboardTips {
		b.WriteString("  " + styleMuted.Render(truncateDisplay(tip, contentW-2)) + "\n")
	}
	b.WriteString("\n")
	b.WriteString(styleHeader.Render(truncateDisplay("Glyphs", contentW)))
	b.WriteString("\n  ")
	// These two lines mix styled spans, so we can't safely cut them mid-ANSI.
	// Fall back to a truncated, unstyled version when they'd overflow the pane
	// (losing color on a very narrow terminal beats a wrap that desyncs scroll).
	glyphLine := styleMuted.Render(fmt.Sprintf(
		"%s island   %s AI agent   %s shell   %s headless   ", "●", glyphAgent, glyphTerminal, glyphHeadless)) +
		styleAccent.Render("◉") + styleMuted.Render(" attached (someone's driving)")
	glyphPlain := fmt.Sprintf("%s island   %s AI agent   %s shell   %s headless   ◉ attached (someone's driving)",
		"●", glyphAgent, glyphTerminal, glyphHeadless)
	if runewidth.StringWidth(glyphPlain) > contentW-2 {
		glyphLine = styleMuted.Render(truncateDisplay(glyphPlain, contentW-2))
	}
	b.WriteString(glyphLine)
	b.WriteString("\n  ")
	stateLine := styleMuted.Render("color = state: ") +
		styleRunning.Render("working") + styleMuted.Render(" · ") +
		styleHibernate.Render("idle/stopped") + styleMuted.Render(" · ") +
		styleNeedsYou.Render("needs you") + styleMuted.Render(" · ") +
		styleErrored.Render("error")
	statePlain := "color = state: working · idle/stopped · needs you · error"
	if runewidth.StringWidth(statePlain) > contentW-2 {
		stateLine = styleMuted.Render(truncateDisplay(statePlain, contentW-2))
	}
	b.WriteString(stateLine)
	b.WriteString("\n  ")
	b.WriteString(styleMuted.Render(truncateDisplay("islands are uniform by default; give one its own color + glyph via island settings (s → Color & glyph)", contentW-2)))
	b.WriteString("\n\n")

	b.WriteString(styleHeader.Render(truncateDisplay("From the shell (scriptable; the TUI is just a front-end)", contentW)))
	b.WriteString("\n")
	shell := [][2]string{
		{"dejima init --repo <url|path>", "provision an island (--local-copy to seed unpushed work)"},
		{"dejima connect <name>", "attach a terminal into an island"},
		{"dejima ls / status <name>", "list islands / detail view"},
		{"dejima exec <name> -- <cmd>", "run a one-shot command inside an island"},
		{"dejima cp <src> <dst>", "copy files in or out"},
		{"dejima attach <name>[/<agent>] <path>", "attach a local file to an agent (in-session: " + attachKeyLabel() + ")"},
		{"dejima token invite --role operator --owner <who> --host <addr>", "onboard a scoped teammate (CLI twin of [I])"},
		{"dejima hibernate|wake|reset|purge", "lifecycle from the CLI"},
		{"dejima image build / upgrade <name>", "rebuild the island image / roll an island onto it"},
		{"dejima auth push / status", "send this machine's Claude login to the daemon host"},
		{"DEJIMA_HOST=host:7273 dejima …", "drive a remote daemon over your tailnet"},
	}
	// Command column is normally 58 cols, but clamp it on a narrow terminal so the
	// padded column + prefix can never exceed the pane (which would wrap).
	colW := 58
	if colW > contentW-4 {
		colW = contentW - 4
	}
	for _, kv := range shell {
		cmd := runewidth.FillRight(truncateDisplay(kv[0], colW), colW)
		prefixW := 2 + runewidth.StringWidth(cmd) + 2
		desc := truncateDisplay(kv[1], contentW-prefixW)
		b.WriteString(fmt.Sprintf("  %s  %s\n", styleAccent.Render(cmd), styleMuted.Render(desc)))
	}

	b.WriteString("\n")
	b.WriteString(styleAccent.Render("[?/esc]") + styleMuted.Render(" close"))
	return b.String()
}

// healthGlyph picks the right colored bullet for a boolean health signal.
func healthGlyph(ok bool) string {
	if ok {
		return styleRunning.Render("●")
	}
	return styleErrored.Render("✗")
}

func (m tuiModel) renderConfirm() string {
	c := m.confirm
	// prompt = the question; input = what to type (its own bold line below the
	// question, so the "how to confirm" step is unmissable instead of buried at
	// the tail of a long sentence). A y/n verb sets input to the default "y".
	var prompt, input string
	switch c.verb {
	case "reset":
		// The old copy — "Clear agent state for %q? (workspace preserved)" — named
		// what survives and not what dies, so it read as reassurance. It isn't:
		// this wipes the shared home volume, which is where every agent's Claude
		// transcripts and every tool login live. An operator pressed [r] meaning
		// "restart so it picks up my new secret" and lost a working session.
		// Name the loss, and name the thing they probably wanted instead.
		prompt = fmt.Sprintf("ERASE agent memory for every agent in %q — all conversation history and all tool logins (gh, npm, …). They come back as blank agents. Cannot be undone; the workspace and your git worktrees are untouched.\n\nIf you meant \"pick up a new secret / setting\", that's Restart on the agent's [s] menu — it keeps the conversation.", c.island)
		input = "the island name (" + c.island + ")"
	case "restart-agent", "restart-agent-cold":
		who := c.agent
		if isl, ok := m.islandByName(c.island); ok {
			if lbl := agentByID(isl, c.agent).Label; lbl != "" {
				who = lbl
			}
		}
		if c.verb == "restart-agent" {
			prompt = fmt.Sprintf("Restart agent %q in %q, continuing its conversation. It relaunches in a fresh shell, so it picks up new secrets and settings.", who, c.island)
		} else {
			prompt = fmt.Sprintf("Restart agent %q in %q COLD — a new conversation. Its history stays on disk but it won't be resumed; use plain Restart to continue where it left off.", who, c.island)
		}
		if c.strict {
			// Mid-task: a restart kills the process and the turn it's in the middle
			// of goes with it. Say so, and make it cost a typed id rather than a key.
			prompt += fmt.Sprintf("\n\n⚠  %s looks like it's working right now. Restarting loses the turn it's in the middle of.", who)
			input = "the agent id (" + c.agent + ")"
		}
	case "upgrade":
		// "the current island image" was the reassuring half of a two-step operation
		// whose first step this prompt never mentioned. Upgrade recreates against
		// whatever image is on the host and then stamps the island with the DAEMON's
		// version — so an island rolled onto a stale image reports itself level, and
		// doctor agrees. Nothing available here can tell how old the host's image is
		// (the daemon reports only whether it exists), so this says what it does and
		// names the step that makes it current, rather than guessing.
		prompt = fmt.Sprintf("Recreate %q against the island image already on the host? This does NOT rebuild the image — if the daemon has been updated since the image was built, rebuild first ([s] → Rebuild the island image). All state preserved.", c.island)
	case "recreate-island":
		// Generic recreate confirm (secrets apply, OOM-priority apply, …): be honest
		// that running agent sessions restart — that's the disruption the operator
		// is consenting to — while reassuring that persisted state survives.
		prompt = fmt.Sprintf("Recreate %q now to apply changes? Running agent sessions restart; workspace + agent state preserved.", c.island)
	case "build-image":
		prompt = "Rebuild the island image? Takes a few minutes; islands pick it up on upgrade."
	case "purge":
		prompt = fmt.Sprintf("DESTROY %q, including all volumes. This cannot be undone.", c.island)
		input = "the island name (" + c.island + ")"
	case "force-purge":
		prompt = fmt.Sprintf("%q has unpushed/uncommitted work that will be LOST. Force-purge anyway?", c.island)
		input = "the island name (" + c.island + ") again"
	case "remove-agent":
		who := c.agent
		if isl, ok := m.islandByName(c.island); ok {
			if lbl := agentByID(isl, c.agent).Label; lbl != "" {
				who = lbl
			}
		}
		// "destroys its worktree" reads as "removes a directory". Say what is IN
		// the directory, and say what survives only after that — the branch really
		// is kept, and putting it first is how the CLI's "(keeps its branch)"
		// managed to be true and reassuring at the same time.
		prompt = fmt.Sprintf("Remove agent %q (id %s) from island %q — deletes its worktree, DISCARDING anything uncommitted or untracked in it. Its branch and commits are kept.", who, c.agent, c.island)
		input = "the agent id (" + c.agent + ")"
	case "force-remove-agent":
		who := c.agent
		if isl, ok := m.islandByName(c.island); ok {
			if lbl := agentByID(isl, c.agent).Label; lbl != "" {
				who = lbl
			}
		}
		prompt = fmt.Sprintf("The worktree guard refused: agent %q has uncommitted work. Remove it anyway and DISCARD that work permanently? Its branch and commits are kept; only what was never committed is lost.", who)
		input = "the agent id (" + c.agent + ") again"
	case "remove-secret":
		prompt = fmt.Sprintf("Remove secret %q from island %q — tools using it will start failing.", c.agent, c.island)
		input = "the secret name (" + c.agent + ")"
	case "remove-terminal":
		prompt = fmt.Sprintf("Close host terminal %s? (kills the shell on the daemon host)", c.agent)
	case "approve-action":
		// The confirm used to name the action by ID alone — and it REPLACES the
		// approvals pane rather than overlaying it (see View), so the description
		// the operator was reading is off-screen by the time they answer. The one
		// verb in the app that executes something on another island was the one
		// whose confirm said least about what it was approving, and the only way to
		// re-read it was to cancel. The pane already says "never approve blind";
		// this is what that has to mean here.
		prompt = "⚠ Approve this DESTRUCTIVE cross-island action? It runs once approved.\n"
		if a, ok := m.findPendingAction(c.agent); ok {
			fromName := a.FromLabel
			if fromName == "" {
				fromName = m.agentDisplayIn(a.From, a.FromAgent)
			}
			toName := a.ToLabel
			if toName == "" {
				toName = m.agentDisplayIn(a.To, a.ToAgent)
			}
			params := a.Params
			if params == "" {
				params = "(none)"
			}
			prompt += fmt.Sprintf("\n  action:  %s\n  from:    %s/%s\n  to:      %s/%s\n  topic:   %s\n  params:  %s\n",
				a.Action, a.From, fromName, a.To, toName, a.Topic, truncate(params, 200))
		} else {
			// The queue is in-memory and TTL-expires; an action can vanish between
			// arming the confirm and rendering it. Say that rather than render a
			// confident-looking prompt with the detail silently missing.
			prompt += fmt.Sprintf("\n  action %s is no longer in the pending queue — it may have expired.\n  Cancel and refresh rather than approving something you can't see.\n", c.agent)
		}
		input = "the action id (" + c.agent + ")"
	case "deny-action":
		prompt = fmt.Sprintf("Deny action %s.", c.agent)
		input = "an optional reason (or leave blank)"
	case "approve-rule":
		prompt = fmt.Sprintf("Approve %s AND auto-approve this link+action going forward.", c.agent)
		input = "'<max> [<ttl>]' (e.g. '20 1h'; blank = unlimited, no expiry)"
	case "open-all-agents":
		prompt = fmt.Sprintf("Open all %d agents of %q in separate windows?", len(m.attachableAgentIDs(c.island)), c.island)
	case "relabel-agent":
		prompt = fmt.Sprintf("Rename agent %s.", c.agent)
		input = "a name (blank clears the label)"
	case "rename-island":
		prompt = fmt.Sprintf("Rename %q.", c.island)
		input = "a display title (blank resets to the name)"
	case "setup-ssh":
		prompt = "Authorize this machine's SSH key for ALL islands and add ~/.ssh/config entries for VS Code/Cursor?"
	case "update-client":
		prompt = fmt.Sprintf("Download %s and replace this dejima binary? (verified against the release checksums)", m.latestRelease)
	case "update-daemon":
		if c.force {
			// The daemon deferred because clients are attached; forcing disconnects
			// them. This is a DISTINCT decision from the first confirm — say so, or
			// it reads as the same prompt asked twice.
			prompt = fmt.Sprintf("The daemon held off — attached terminal(s) would be disconnected. Force the update to %s and restart now?", m.latestRelease)
		} else {
			prompt = fmt.Sprintf("Update the daemon to %s? This RESTARTS the daemon and closes ALL open terminals fleet-wide — containers and agents keep running, you just reattach.", m.latestRelease)
		}
	}
	// Render inside the centered styleMenuBox (View supplies the border): a clear
	// title, the question, a BOLD input line, the typed answer with a cursor, and
	// a key hint — so the confirm is an unmissable pop-up and "how to say yes" is
	// obvious, not buried.
	title := styleHeader.Render("Confirm")
	switch c.verb {
	case "purge", "force-purge", "reset", "remove-agent", "force-remove-agent", "remove-terminal":
		title = styleErrored.Render("⚠  Confirm")
	}
	// Wrap the question so a long one doesn't run off the box.
	width := m.width - 10
	if width > 76 {
		width = 76
	}
	if width < 24 {
		width = 24
	}
	question := lipgloss.NewStyle().Width(width).Render(prompt)

	// For an update, show a short "what's in this release" blurb (from the curated
	// release notes) plus a link to read the rest — so applying an update is an
	// informed choice, not a leap. Standard for every release: the notes are the
	// GitHub release body, which we curate on each tag; this just surfaces them.
	var extra string
	if c.verb == "update-client" || c.verb == "update-daemon" {
		if b := releaseBlurb(m.latestNotes); b != "" {
			extra = "\n\n" + styleHeader.Render("What's in "+m.latestRelease) + "\n" +
				lipgloss.NewStyle().Width(width).Render(styleMuted.Render(b))
			if m.latestURL != "" {
				extra += "\n" + styleMuted.Render("Full notes: "+m.latestURL)
			}
		}
	}

	// The action line: for a y/n verb, "▸ Type  y  then Enter"; for a typed verb,
	// name what to type. The typed answer + cursor sit right after it.
	verb := "Type"
	what := input
	if what == "" {
		what = "y"
	}
	action := styleAccent.Render("▸ "+verb+" ") +
		styleTitle.Render(what) +
		styleAccent.Render(" then press Enter")
	answerLine := styleHeader.Render("  › ") + styleTitle.Render(c.answer+"▌")

	hint := styleMuted.Render("Enter = confirm    ·    Esc = cancel")
	return title + "\n\n" + question + extra + "\n\n" + action + "\n" + answerLine + "\n\n" + hint
}

// releaseBlurb distills a short, plain "what's in this update" line from a release
// body (markdown): the first prose paragraph, past any leading heading, with the
// markdown leaders/emphasis stripped and the length capped. Enough to say what the
// update is in the confirm pop-up without reproducing the whole notes.
func releaseBlurb(notes string) string {
	var para []string
	for _, ln := range strings.Split(notes, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" {
			if len(para) > 0 {
				break // end of the first paragraph
			}
			continue
		}
		if strings.HasPrefix(t, "#") { // a heading: skip it, take the prose that follows
			if len(para) > 0 {
				break
			}
			continue
		}
		t = strings.TrimLeft(t, "-*># ") // list/quote/emphasis leaders
		para = append(para, t)
	}
	blurb := strings.Join(para, " ")
	blurb = strings.ReplaceAll(blurb, "**", "")
	blurb = strings.ReplaceAll(blurb, "`", "")
	const max = 240
	if len(blurb) > max {
		blurb = strings.TrimSpace(blurb[:max]) + "…"
	}
	return blurb
}

// renderActionMenu draws the inner content of the per-row context popup: a
// title, the gated items (selected row highlighted, destructive ones in alarm
// color), and a key hint. styleMenuBox supplies the border.
func (m tuiModel) renderActionMenu() string {
	am := m.menu
	var b strings.Builder
	b.WriteString(styleHeader.Render(am.title))
	b.WriteString("\n\n")
	// Nav buttons (level-switching) ride at the top; a rule separates them from the
	// row's own actions.
	navCount, boundaryCount := 0, 0
	for _, it := range am.items {
		if it.nav {
			navCount++
		}
		if it.boundary {
			boundaryCount++
		}
	}
	for i, it := range am.items {
		if i == navCount && navCount > 0 {
			// A DOUBLE rule when a boundary group follows, because what separates
			// it from the nav buttons is not the same kind of break as what
			// separates ordinary settings from each other. The heavier rule is the
			// only thing carrying "these two cross the containment boundary".
			rule := "   ──────────────────────────"
			if boundaryCount > 0 {
				rule = "   ══════════════════════════"
			}
			b.WriteString(styleMuted.Render(rule) + "\n")
		}
		if boundaryCount > 0 && i == navCount+boundaryCount {
			b.WriteString(styleMuted.Render("   ──────────────────────────") + "\n")
		}
		mark := "   "
		if i == am.sel && !it.disabled {
			mark = styleAccent.Render(" ▸ ")
		}
		st := lipgloss.NewStyle()
		switch {
		case it.disabled:
			st = styleMuted
		case i == am.sel:
			st = styleSelected
		case it.danger:
			st = styleErrored
		}
		// Only menu items backed by a global hotkey advertise a "[key]"; menu-only
		// (open-func) and disabled lines omit the empty bracket.
		accel := ""
		if it.key != "" {
			accel = styleMuted.Render("  [" + it.key + "]")
		}
		// A trailing "(…)" gloss is rendered muted so the action name reads first.
		label := st.Render(it.label)
		if !it.disabled {
			if name := menuActionName(it.label); name != it.label {
				label = st.Render(name) + styleMuted.Render(it.label[len(name):])
			}
		}
		b.WriteString(mark + label + accel + "\n")
	}
	b.WriteString("\n")
	b.WriteString(styleMuted.Render("↑/↓ move · ⏎ select · esc close"))
	return b.String()
}

// renderSettings draws the general-settings overlay — either the top
// preferences list or the editor radio sub-page.
func (m tuiModel) renderSettings() string {
	st := m.settings
	var b strings.Builder
	row := func(i int, mark, text string) {
		lead := "   "
		style := lipgloss.NewStyle()
		if i == st.sel {
			lead = styleAccent.Render(" ▸ ")
			style = styleSelected
		}
		b.WriteString(lead + mark + style.Render(text) + "\n")
	}

	if st.page == settingsEditor {
		b.WriteString(styleHeader.Render("Dejima settings · preferred editor"))
		b.WriteString("\n")
		b.WriteString(styleMuted.Render("which editor 'c' opens an island in (Remote-SSH, at /workspace)"))
		b.WriteString("\n\n")
		for i, c := range editorChoices {
			dot := "○ "
			if c.cmd == m.editor {
				dot = "● "
			}
			row(i, dot, c.label)
		}
		b.WriteString("\n")
		b.WriteString(styleMuted.Render("↑/↓ move · ⏎ choose · esc back"))
		return b.String()
	}
	if st.page == settingsTerminal {
		cur := ""
		if cfg, err := clientcfg.Load(); err == nil {
			cur = cfg.Terminal
		}
		b.WriteString(styleHeader.Render("Settings · default terminal"))
		b.WriteString("\n")
		b.WriteString(styleMuted.Render("which terminal new windows spawn into (DEJIMA_TERMINAL overrides)"))
		b.WriteString("\n\n")
		for i, c := range terminalChoices {
			dot := "○ "
			if c.cmd == cur {
				dot = "● "
			}
			row(i, dot, c.label)
		}
		b.WriteString("\n")
		b.WriteString(styleMuted.Render("↑/↓ move · ⏎ choose · esc back"))
		return b.String()
	}

	if st.page == settingsProviders {
		return m.renderProviders()
	}
	if st.page == settingsLocal {
		b.WriteString(styleHeader.Render("Settings · local models"))
		b.WriteString("\n")
		b.WriteString(styleMuted.Render("a host inference backend islands share; manage with `dejima local`"))
		b.WriteString("\n\n")
		switch {
		case st.localErr != "":
			b.WriteString(styleErrored.Render("couldn't load status: " + st.localErr))
			b.WriteString("\n")
		case st.localStatus == nil:
			b.WriteString(styleMuted.Render("loading…"))
			b.WriteString("\n")
		default:
			ls := st.localStatus
			var state string
			switch {
			case ls.Running:
				state = styleRunning.Render("running")
			case ls.Installed:
				state = styleWaiting.Render("installed (not running)")
			default:
				state = styleMuted.Render("not installed")
			}
			b.WriteString(fmt.Sprintf("backend:  %s\n", ls.Backend))
			b.WriteString("status:   " + state + "\n")
			b.WriteString(styleMuted.Render(fmt.Sprintf("endpoint: %s  (provider %q)", ls.Endpoint, ls.Provider)) + "\n")
			if ls.HostRAMGiB > 0 {
				b.WriteString(styleMuted.Render(fmt.Sprintf("host RAM: %d GiB", ls.HostRAMGiB)) + "\n")
			}
			b.WriteString("\n")
			if len(ls.Models) == 0 {
				// The CLI hint is for the case the rows can't cover: a model
				// outside the curated catalog. When there's a Pull row below,
				// repeating a command to retype is what this page stopped being.
				hint := "no models pulled — `dejima local pull <model>`"
				for _, act := range st.localActs {
					if strings.HasPrefix(act.verb, "pull") {
						hint = "no models pulled"
						break
					}
				}
				b.WriteString(styleMuted.Render(hint) + "\n")
			} else {
				b.WriteString("pulled models:\n")
				for _, mdl := range ls.Models {
					line := "  • " + mdl.Ref
					if mdl.Size != "" {
						line += styleMuted.Render("  " + mdl.Size)
					}
					b.WriteString(line + "\n")
				}
			}
			if top := ls.Recommend.Top; top != nil && localModelPulled(ls, *top) {
				// Already pulled, so there's no row for it — say why it's the one
				// to point an agent at.
				b.WriteString("\n" + styleMuted.Render(fmt.Sprintf(
					"recommended for this host: %s (%s) — pulled", top.Alias, top.Params)) + "\n")
			}
			// What has to be restarted, answered where the question is asked. It is
			// narrower than it looks — the agent, not the island and not the daemon —
			// and every wider guess costs the operator something real. See
			// localModelsAppliedNote.
			if note := localModelsAppliedNote(ls); note != "" {
				b.WriteString("\n" + styleMuted.Render(note) + "\n")
			}
		}
		if st.localNotice != "" {
			b.WriteString("\n" + st.localNotice + "\n")
		}
		if len(st.localActs) > 0 {
			b.WriteString("\n")
			for i, act := range st.localActs {
				lead, style := "   ", lipgloss.NewStyle()
				if i == st.sel {
					lead, style = styleAccent.Render(" ▸ "), styleSelected
				}
				b.WriteString(lead + style.Render(act.label) + "\n")
			}
			b.WriteString("\n")
			b.WriteString(styleMuted.Render("↑/↓ move · ⏎ run (hands over the terminal) · esc back"))
			return b.String()
		}
		b.WriteString("\n")
		b.WriteString(styleMuted.Render("esc back"))
		return b.String()
	}

	b.WriteString(styleHeader.Render("Dejima settings"))
	b.WriteString("\n")
	// Version line: this client, the connected daemon (when it differs), and
	// whether anything's behind the latest release.
	ver := "dejima " + version.Version
	if m.overview != nil && m.overview.DaemonVersion != "" && m.overview.DaemonVersion != version.Version {
		ver += " · daemon " + m.overview.DaemonVersion
	}
	switch {
	case m.clientUpdate || m.daemonUpdate:
		ver += "  ·  " + styleWaiting.Render("update available → "+m.updateParts())
	case m.latestRelease != "":
		ver += "  ·  " + styleRunning.Render("up to date")
	}
	b.WriteString(styleMuted.Render(ver))
	b.WriteString("\n\n")

	editorLabel := editorChoices[editorIndex(m.editor)].label
	groupState := "off"
	if m.grouped {
		groupState = "on"
	}
	target := m.activeLabel
	if target == "" {
		target = "local"
	}
	updateRow := "Update                    " + styleMuted.Render("up to date")
	switch {
	case m.clientUpdate:
		updateRow = "Update                    " + styleWaiting.Render("→ "+m.latestRelease)
	case m.daemonUpdate:
		updateRow = "Update                    " + styleWaiting.Render("daemon → "+m.latestRelease+" (restarts daemon)")
	}
	githubRow := "GitHub                    "
	if miss := m.githubMissingCredIslands(); len(miss) > 0 {
		githubRow += styleWaiting.Render(fmt.Sprintf("⚠ %d island(s) need reconnect", len(miss))) + styleMuted.Render("  →")
	} else {
		githubRow += styleMuted.Render("connect your GitHub for private repos") + styleMuted.Render("  →")
	}
	// Order: display prefs (editor, grouping) · where you connect · account &
	// collaborators (GitHub + Team, adjacent) · updates (the maintenance pair, last).
	row(0, "", "Preferred editor          "+styleMuted.Render(editorLabel)+styleMuted.Render("  →"))
	row(1, "", "Group islands by repo     "+styleMuted.Render(groupState))
	row(2, "", "Connection target         "+styleMuted.Render(target)+styleMuted.Render("  →"))
	row(3, "", githubRow)
	row(4, "", "Team & invites            "+styleMuted.Render("invite a teammate, revoke access")+styleMuted.Render("  →"))
	row(5, "", "Check for updates")
	row(6, "", updateRow)
	row(7, "", "Local models              "+styleMuted.Render("shared open-weights models (Ollama)")+styleMuted.Render("  →"))
	row(8, "", "Provider keys             "+styleMuted.Render("Anthropic / OpenAI / Google API keys")+styleMuted.Render("  →"))
	row(9, "", "Default terminal          "+styleMuted.Render("which terminal new windows open in")+styleMuted.Render("  →"))
	// SSH access came off the header's server line, which printed the address on
	// every redraw of every session for a value you copy once when wiring up an
	// editor. It is not gone — it is here, WITH the address, beside the setup
	// action that makes it usable. "off" is stated rather than left blank: an
	// empty row cannot be told apart from one that failed to load.
	sshRow := "SSH access                "
	if m.overview != nil && m.overview.SSHAddr != "" {
		sshRow += styleMuted.Render(m.overview.SSHAddr+" · authorize this machine") + styleMuted.Render("  →")
	} else {
		sshRow += styleMuted.Render("off — start dejimad with --ssh")
	}
	row(10, "", sshRow)
	b.WriteString("\n")
	b.WriteString(styleMuted.Render("↑/↓ move · ⏎ select · esc close"))
	return b.String()
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// islandIdentityColors / islandIdentityGlyphs are the palette the visual-identity
// EDITOR offers (see tui_identity.go). They are NOT auto-assigned: islands look
// uniform by default (see islandIdentityDefault), and a color/glyph is opt-in per
// island via the actions menu. Colors are light-medium so they show on both the
// default dark background and the selected-row highlight, and deliberately avoid
// the state hues (green/amber/red); glyphs avoid the lifecycle glyphs.
var islandIdentityColors = []lipgloss.Color{
	"#ffffff", // the default (uniform) — first so the editor opens on it
	"#60a5fa", "#a78bfa", "#22d3ee", "#f472b6", "#2dd4bf",
	"#e879f9", "#38bdf8", "#818cf8", "#f0abfc", "#5eead4",
}

var islandIdentityGlyphs = []string{"◆", "▲", "★", "■", "◈", "✦", "♦", "⬟"}

// islandIdentityDefaultColor / Glyph are the uniform default every island wears
// until the operator sets one: white + a neutral glyph. (The per-island
// hash-distinct coloring was dropped — it carried no meaning; distinctness is
// now opt-in.)
const islandIdentityDefaultColor = "#ffffff"

var islandIdentityDefaultGlyph = islandIdentityGlyphs[0] // ◆

// islandIdentity returns the uniform default identity (white + neutral glyph) —
// the same for every island. A per-island override comes from islandVisual when
// the operator has set one.
func islandIdentity(name string) (lipgloss.Style, string) {
	_ = name // uniform default; name no longer hashed into a distinct color/glyph
	return lipgloss.NewStyle().Foreground(lipgloss.Color(islandIdentityDefaultColor)), islandIdentityDefaultGlyph
}

// islandVisual is the read-through used everywhere the dashboard draws an
// island's identity: the operator's stored override (isl.Identity, set via the
// editor / PUT) when present and valid, otherwise the deterministic per-name
// default. One seam so a stored identity and the default render identically.
func islandVisual(isl api.IslandInfo) (lipgloss.Style, string) {
	if isl.Identity != nil && isl.Identity.Glyph != "" && isl.Identity.Color != "" {
		return lipgloss.NewStyle().Foreground(lipgloss.Color(isl.Identity.Color)), isl.Identity.Glyph
	}
	return islandIdentity(isl.Name)
}

func glyphFor(isl api.IslandInfo) string {
	if isl.AgentState != nil && isl.AgentState.Latest == "waiting-for-input" {
		return styleWaiting.Render("!")
	}
	switch isl.Container {
	case "running":
		return styleRunning.Render("●")
	case "exited", "stopped", "paused", "created":
		return styleHibernate.Render("⏸")
	case "missing":
		return styleErrored.Render("◌")
	default:
		return styleErrored.Render("✱")
	}
}

func shortStatus(isl api.IslandInfo, transient string) string {
	if transient != "" {
		return styleAccent.Render(transient + "…")
	}
	parts := []string{isl.Container}
	if isl.Stats != nil && isl.Container == "running" {
		parts = append(parts, fmt.Sprintf("%s · %.0f%%", humanBytes(isl.Stats.MemoryUsageBytes), isl.Stats.CPUPercent))
		// Flag memory pressure on the row so the fleet shows a runaway agent at a
		// glance (a3 usage #1) — only when near the cap, else the row stays quiet.
		if pct, ok := memUsagePct(isl.Stats); ok {
			if st, flag := nearCapStyle(pct); flag {
				parts = append(parts, st.Render(fmt.Sprintf("mem %.0f%% ⚠", pct)))
			}
		}
	}
	// Per-agent type belongs on each agent row, not here — an island's first
	// agent's type says nothing about the rest. (See agentRowText.)
	return strings.Join(parts, " · ")
}

// memUsagePct returns an island's memory use as a percent of its limit, and
// whether a usable figure exists (limit > 0). The cgroup limit is the real
// ceiling, so this approaching 100% is the runaway-agent signal (a3 usage #1).
func memUsagePct(s *api.IslandStats) (float64, bool) {
	if s == nil || s.MemoryLimitBytes == 0 {
		return 0, false
	}
	return float64(s.MemoryUsageBytes) / float64(s.MemoryLimitBytes) * 100, true
}

// parseCapBytes parses a configured size cap like "20G" / "512m" / "2g" into
// bytes (binary units, matching humanBytes). ok=false for empty/unparseable —
// callers then skip the %-of-cap and just show the raw usage.
func parseCapBytes(s string) (uint64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	mult := uint64(1)
	switch last := s[len(s)-1]; last {
	case 'k', 'K':
		mult = 1 << 10
	case 'm', 'M':
		mult = 1 << 20
	case 'g', 'G':
		mult = 1 << 30
	case 't', 'T':
		mult = 1 << 40
	}
	if mult > 1 {
		s = strings.TrimSpace(s[:len(s)-1])
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return uint64(n * float64(mult)), true
}

// nearCapStyle flags a usage percent: red at/over 90 (about to OOM), amber
// at/over 75, else not flagged (ok=false → render it plainly).
func nearCapStyle(pct float64) (lipgloss.Style, bool) {
	switch {
	case pct >= 90:
		return styleErrored, true
	case pct >= 75:
		return styleWaiting, true
	default:
		return lipgloss.Style{}, false
	}
}

func coloredStateText(isl *api.IslandInfo) string {
	switch isl.Container {
	case "running":
		return styleRunning.Render("running")
	case "exited", "stopped":
		return styleHibernate.Render("hibernated")
	case "missing":
		return styleErrored.Render("missing")
	default:
		return isl.Container
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n < 4 {
		return s[:n]
	}
	return s[:n-1] + "…"
}

// truncateDisplay shortens s to fit w terminal columns measured by display width
// (not bytes), appending … when it clips. Rune- and wide-char-aware, so it never
// splits a multibyte glyph (·, —, ⏎) mid-sequence. Operate on UNSTYLED text —
// truncate before applying lipgloss styles. Introducing no wraps keeps the help
// overlay's line count stable, so the scroll window stays in sync.
func truncateDisplay(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if runewidth.StringWidth(s) <= w {
		return s
	}
	target := w - 1 // reserve a column for the ellipsis
	var b strings.Builder
	width := 0
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if width+rw > target {
			break
		}
		b.WriteRune(r)
		width += rw
	}
	b.WriteRune('…')
	return b.String()
}

func timeAgo(t time.Time) string {
	d := time.Since(t).Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// timeUntil is timeAgo's forward-looking sibling: a short "in 5m" / "in 2h" for
// a future instant (or "now" once it's passed). Used for auto-approve-rule expiry.
func timeUntil(t time.Time) string {
	d := time.Until(t).Round(time.Second)
	if d <= 0 {
		return "now"
	}
	return "in " + timeAgo(time.Now().Add(-d))
}

// humanDuration formats an elapsed span as up to two units ("1h 14m", "3m 02s",
// "2d 4h") — coarser than timeAgo but more legible for an uptime field.
func humanDuration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh", int(d.Hours()/24), int(d.Hours())%24)
	}
}

// eventsForAgent narrows the island event log to one agent's events, preserving
// order. Island-scoped events (empty Agent) are excluded.
func eventsForAgent(evs []events.Event, agentID string) []events.Event {
	out := make([]events.Event, 0, len(evs))
	for _, e := range evs {
		if e.Agent == agentID {
			out = append(out, e)
		}
	}
	return out
}

// renderRecent appends a "Recent" section listing up to six of the given events
// (assumed newest-first, as the API returns them). No-op when evs is empty.
// Shared by the island and per-agent detail panels.
func renderRecent(b *strings.Builder, evs []events.Event) {
	if len(evs) == 0 {
		return
	}
	b.WriteString("\n")
	b.WriteString(styleHeader.Render("Recent"))
	b.WriteString("\n")
	n := 6
	if len(evs) < n {
		n = len(evs)
	}
	for _, e := range evs[:n] {
		b.WriteString(fmt.Sprintf("  %s  %s\n",
			styleMuted.Render(timeAgo(e.Timestamp)), eventSummary(e)))
	}
}

// _ = exec to avoid an unused-import error if we change the connect path later.
var _ = exec.Command
