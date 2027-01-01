package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

// Per-island disk was populated only by the DETAIL endpoint. Every surface
// that shows a LIST — the TUI's island rows, the phone client's Fleet view and
// its largest-islands panel — therefore showed nothing, and the operator who
// keeps running out of storage had the one number they wanted missing from
// every screen that could have shown it.
//
// It is read from the cache ONLY. The list is the hot path, both clients poll
// it every few seconds, and `docker system df -v` takes seconds on a loaded
// host. /v1/overview refreshes the cache on its own cadence and the list rides
// along.

func listIslandsJSON(t *testing.T, h http.Handler) []IslandInfo {
	t.Helper()
	rr := do(t, h, http.MethodGet, "/v1/islands", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /v1/islands: %d %s", rr.Code, rr.Body.String())
	}
	var out []IslandInfo
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode islands: %v", err)
	}
	return out
}

// THE CONTROL, and the reason this is cache-only: listing islands must not
// take a `docker system df -v` reading. If it did, every poll from every
// client would pay seconds on a loaded host — which is the shape of the
// /v1/overview cost this repo already has.
func TestListingIslandsTakesNoVolumeReading(t *testing.T) {
	h, f := newTestServer(t)
	if rr := do(t, h, http.MethodPost, "/v1/islands", `{"repo":"r","name":"proj"}`); rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	before := f.volumeSizeReadings()
	listIslandsJSON(t, h)
	listIslandsJSON(t, h)
	if got := f.volumeSizeReadings(); got != before {
		t.Errorf("listing islands took %d volume readings; the hot path must use "+
			"the cache and never refresh it", got-before)
	}
}

// And the subject: once something has warmed the cache, the list carries disk.
func TestListedIslandsCarryDiskOnceTheCacheIsWarm(t *testing.T) {
	h, f := newTestServer(t)
	if rr := do(t, h, http.MethodPost, "/v1/islands", `{"repo":"r","name":"proj"}`); rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}

	// Cold: no figure, rather than a slow one.
	for _, isl := range listIslandsJSON(t, h) {
		if isl.Disk != nil {
			t.Fatalf("island %s reported disk before any reading was taken", isl.Name)
		}
	}

	f.mu.Lock()
	f.volumeSizes = map[string]int64{
		"dejima-proj-workspace": 7 << 30,
		"dejima-proj-home":      3 << 30,
	}
	f.mu.Unlock()

	// /v1/overview is what refreshes the cache.
	if rr := do(t, h, http.MethodGet, "/v1/overview", ""); rr.Code != http.StatusOK {
		t.Fatalf("overview: %d", rr.Code)
	}

	got := listIslandsJSON(t, h)
	if len(got) != 1 {
		t.Fatalf("want 1 island, got %d", len(got))
	}
	d := got[0].Disk
	if d == nil {
		t.Fatal("the list still carries no disk after the cache was warmed — " +
			"every list surface stays blank")
	}
	if d.WorkspaceBytes != 7<<30 || d.HomeBytes != 3<<30 || d.TotalBytes != 10<<30 {
		t.Errorf("disk = %+v; want workspace 7GiB, home 3GiB, total 10GiB", *d)
	}
}
