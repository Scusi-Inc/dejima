package api

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// A codex app-server pid file outlives its process whenever the daemon dies
// without cleaning up — an OOM kill, a full filesystem, a container stopped
// mid-write. codex then reads it, concludes a daemon is already running, and
// waits for a control socket that never appears:
//
//	Error: app server did not become ready on
//	/home/dejima/.codex/app-server-control/app-server-control.sock
//
// It is permanent. Every later start reads the same file; reinstalling codex
// changes nothing, because the stale file is state rather than code. The
// operator sees the agent exit the instant it launches, forever.
//
// init.sh clears a pid file whose process is gone. These run that function FOR
// REAL — extracted from the shipped script, not reimplemented — because a test
// that restates the logic proves only that two copies agree.

// runSweep extracts clear_stale_app_server_pids from the shipped init.sh and
// runs it against dir as HOME_CODEX.
func runSweep(t *testing.T, home string) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	init := filepath.Join(root, "image", "agents", "codex", "init.sh")
	script := `
set -uo pipefail
HOME_CODEX="` + home + `"
eval "$(sed -n '/^clear_stale_app_server_pids()/,/^}/p' ` + init + `)"
clear_stale_app_server_pids
`
	out, err := exec.Command("bash", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("running the sweep failed: %v\n%s", err, out)
	}
}

func pidFile(t *testing.T, home, name, contents string) string {
	t.Helper()
	dir := filepath.Join(home, "app-server-daemon")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The subject: a pid naming a process that no longer exists is removed.
func TestStaleCodexPidFileIsCleared(t *testing.T) {
	home := t.TempDir()
	// PID 0x7FFFFFFF is above any real pid_max; nothing can be running there.
	f := pidFile(t, home, "daemon.pid", "2147483647\n")
	runSweep(t, home)
	if _, err := os.Stat(f); err == nil {
		t.Error("a pid file naming a dead process survived the sweep, so codex " +
			"will keep refusing to start its app-server")
	}
}

// THE CONTROL, and the one that matters more. If this sweep removed a live
// daemon's pid file it would break working islands to fix broken ones — a
// strictly worse trade. PIDs are also reused, so a stale file can name an
// unrelated live process; leaving it is the conservative error.
func TestLiveCodexPidFileIsLeftAlone(t *testing.T) {
	home := t.TempDir()
	f := pidFile(t, home, "daemon.pid", strconv.Itoa(os.Getpid())+"\n")
	runSweep(t, home)
	if _, err := os.Stat(f); err != nil {
		t.Errorf("the sweep deleted the pid file of a RUNNING process: %v", err)
	}
}

// Garbage is treated as stale: an empty or unparseable file names no process,
// and leaving it reproduces the wedge it exists to clear.
func TestUnparseableCodexPidFileIsCleared(t *testing.T) {
	home := t.TempDir()
	for _, body := range []string{"", "\n", "not-a-pid\n"} {
		f := pidFile(t, home, "daemon.pid", body)
		runSweep(t, home)
		if _, err := os.Stat(f); err == nil {
			t.Errorf("a pid file containing %q survived the sweep", body)
		}
	}
}

// Every pid file codex keeps, not just daemon.pid — the island that wedged had
// daemon.pid AND daemon-updater.pid left behind, and clearing one is no fix.
func TestAllStaleAppServerPidFilesAreCleared(t *testing.T) {
	home := t.TempDir()
	names := []string{"daemon.pid", "daemon-updater.pid", "app-server.pid", "app-server-updater.pid"}
	var files []string
	for _, n := range names {
		files = append(files, pidFile(t, home, n, "2147483647\n"))
	}
	runSweep(t, home)
	for i, f := range files {
		if _, err := os.Stat(f); err == nil {
			t.Errorf("%s survived the sweep", names[i])
		}
	}
}

// A missing state dir is the normal case on a fresh island and must not error.
func TestSweepOnAnIslandWithNoAppServerStateIsQuiet(t *testing.T) {
	runSweep(t, t.TempDir())
}
