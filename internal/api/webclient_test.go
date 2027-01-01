package api

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	dejima "github.com/aoos/dejima"
)

// The phone client ships inside the daemon binary. An embed directive and a
// source tree can disagree silently — the build succeeds, the binary ships,
// and the first person to open /app gets a blank page. These make that a test
// failure instead.

func TestMobileWebAssetsAreEmbedded(t *testing.T) {
	sub, err := fs.Sub(dejima.MobileWebFS, "web")
	if err != nil {
		t.Fatalf("web/ is not embedded: %v", err)
	}
	for _, want := range []string{"index.html", "app.css", "app.js"} {
		b, err := fs.ReadFile(sub, want)
		if err != nil {
			t.Errorf("%s missing from the embedded client: %v", want, err)
			continue
		}
		if len(b) == 0 {
			t.Errorf("%s is embedded but empty", want)
		}
	}
}

func TestWebClientServesTheApp(t *testing.T) {
	h, _ := newTestServer(t)
	rr := do(t, h, http.MethodGet, "/app", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /app: %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "<title>Dejima</title>") {
		t.Errorf("GET /app did not serve index.html; got %.120q", rr.Body.String())
	}
}

// The client routes on the URL fragment, so a reload of a sub-path must still
// boot the app rather than 404.
func TestWebClientFallsBackToIndexForRoutes(t *testing.T) {
	h, _ := newTestServer(t)
	rr := do(t, h, http.MethodGet, "/app/fleet", "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "<title>Dejima</title>") {
		t.Errorf("GET /app/fleet should serve index.html; got %d", rr.Code)
	}
}

// THE CONTROL for the test above. A catch-all that answers every path with
// index.html would pass it while making a missing script return HTML — which
// the browser reports as a syntax error on line 1 of a page that looks fine.
func TestWebClientMissingAssetIs404(t *testing.T) {
	h, _ := newTestServer(t)
	for _, p := range []string{"/app/nope.js", "/app/missing.css", "/app/sub/gone.png"} {
		if rr := do(t, h, http.MethodGet, p, ""); rr.Code != http.StatusNotFound {
			t.Errorf("GET %s returned %d, want 404 — a missing asset must not be "+
				"swallowed into index.html", p, rr.Code)
		}
	}
}

// Real assets still come back as themselves.
func TestWebClientServesRealAssets(t *testing.T) {
	h, _ := newTestServer(t)
	rr := do(t, h, http.MethodGet, "/app/app.js", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /app/app.js: %d", rr.Code)
	}
	if strings.Contains(rr.Body.String(), "<title>") {
		t.Error("app.js came back as HTML")
	}
}

// The client must not be reachable by an in-island token. It is a control-plane
// surface: it reads the whole fleet. Absence from tokenRouteAccess is what
// denies it, and absence is exactly the kind of thing a refactor restores by
// accident.
func TestWebClientIsNotReachableByAnIslandToken(t *testing.T) {
	for route := range tokenRouteAccess {
		if strings.Contains(route, "/app") {
			t.Errorf("%q is in the island-token allow-list; the phone client "+
				"reads every island and must stay operator-only", route)
		}
	}
}

// The agent-status ladder exists twice: agentStatus() in the TUI and
// agentStatus() in web/app.js. Two clients disagreeing about whether an agent
// NEEDS YOU is worse than either being wrong, and the drift is silent — the
// phone simply stops showing a state nobody removed.
//
// This does not compare logic, which it cannot. It asserts the client knows
// every signal the daemon can emit: add a case to the Go ladder, and this
// fails until the client learns it too.
func TestPhoneClientKnowsEveryAgentSignal(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	js, err := os.ReadFile(filepath.Join(root, "web", "app.js"))
	if err != nil {
		t.Fatalf("read the phone client: %v", err)
	}
	tui, err := os.ReadFile(filepath.Join(root, "cmd", "dejima", "tui.go"))
	if err != nil {
		t.Fatalf("read tui.go: %v", err)
	}
	// The shim signals the TUI's ladder branches on, as string literals.
	re := regexp.MustCompile(`latest == "([a-z-]+)"`)
	m := re.FindAllStringSubmatch(string(tui), -1)
	if len(m) == 0 {
		t.Fatal("found no `latest == \"…\"` comparisons in tui.go — this guard is " +
			"reading nothing, which is the failure it exists to catch")
	}
	for _, g := range m {
		if !strings.Contains(string(js), `'`+g[1]+`'`) {
			t.Errorf("the TUI branches on agent signal %q and web/app.js never mentions it; "+
				"the phone will silently ignore that state", g[1])
		}
	}
}
