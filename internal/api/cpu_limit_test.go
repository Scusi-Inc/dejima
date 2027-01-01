package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

// A CPU cap was settable only at create (`dejima new --cpus`) and defaulted to
// unlimited, so an island that already existed could take the whole host. A
// seven-agent island reached 410% — four cores — and took the Docker VM down,
// and nothing could bound it afterwards: the plumbing to `--cpus` existed, the
// API field did not.
//
// The pointer is the design. "leave it alone" and "remove the cap" are
// different instructions and one empty string cannot carry both.

func putResources(t *testing.T, h http.Handler, island, body string) *UpdateResourcesResponse {
	t.Helper()
	rr := do(t, h, http.MethodPut, "/v1/islands/"+island+"/resources", body)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT resources %s: %d %s", body, rr.Code, rr.Body.String())
	}
	var out UpdateResourcesResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return &out
}

func islandWithCPU(t *testing.T) (http.Handler, *fakeRuntime) {
	t.Helper()
	h, f := newTestServer(t)
	if rr := do(t, h, http.MethodPost, "/v1/islands", `{"repo":"r","name":"proj"}`); rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	return h, f
}

func TestCPULimitIsStoredAndAppliedLive(t *testing.T) {
	h, f := islandWithCPU(t)
	got := putResources(t, h, "proj", `{"cpus":"2"}`)
	if got.Resources.CPUs != "2" {
		t.Errorf("stored cpus = %q, want 2", got.Resources.CPUs)
	}
	cpus, calls := f.lastCPUs()
	if calls == 0 {
		t.Fatal("no live update reached the runtime; the cap would only apply on recreate")
	}
	if cpus == nil || *cpus != "2" {
		t.Errorf("runtime got cpus = %v, want \"2\"", cpus)
	}
	if got.RestartRequired {
		t.Error("a CPU change needs no restart — docker update applies it live")
	}
}

// Clearing the cap must reach the runtime as an explicit empty string, not as
// "unchanged". Without this an operator who capped an island at 2 cores could
// never get back to uncapped without recreating the container.
func TestClearingTheCPULimitReachesTheRuntime(t *testing.T) {
	h, f := islandWithCPU(t)
	putResources(t, h, "proj", `{"cpus":"2"}`)
	got := putResources(t, h, "proj", `{"cpus":""}`)
	if got.Resources.CPUs != "" {
		t.Errorf("stored cpus = %q, want empty", got.Resources.CPUs)
	}
	cpus, _ := f.lastCPUs()
	if cpus == nil {
		t.Fatal("clearing the cap passed no --cpus flag, so docker was never told; " +
			"this is the nil-vs-empty distinction the pointer exists for")
	}
	if *cpus != "" {
		t.Errorf("runtime got cpus = %q, want empty (unlimited)", *cpus)
	}
}

// THE CONTROL. Omitting cpus must leave it alone and pass no flag — otherwise
// every memory or priority change would silently reset an island's CPU cap.
func TestOmittingCPUsTouchesNothing(t *testing.T) {
	h, f := islandWithCPU(t)
	putResources(t, h, "proj", `{"cpus":"4"}`)

	got := putResources(t, h, "proj", `{"memory":"2G"}`)
	if got.Resources.CPUs != "4" {
		t.Errorf("a memory-only update changed cpus to %q; it must stay 4", got.Resources.CPUs)
	}
	cpus, _ := f.lastCPUs()
	if cpus != nil {
		t.Errorf("a memory-only update passed --cpus %q; omitted must mean untouched", *cpus)
	}
}

// Garbage is refused here rather than by docker, whose error arrives as an
// opaque CLI failure attributed to the island.
func TestNonsenseCPULimitIsRejected(t *testing.T) {
	h, _ := islandWithCPU(t)
	for _, body := range []string{`{"cpus":"lots"}`, `{"cpus":"0"}`, `{"cpus":"-2"}`, `{"cpus":"2 cores"}`} {
		rr := do(t, h, http.MethodPut, "/v1/islands/proj/resources", body)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s accepted with %d, want 400", body, rr.Code)
		}
	}
}

// Fractional cores are legitimate — `--cpus 0.5` is how you park a noisy
// island without stopping it.
func TestFractionalCPULimitIsAccepted(t *testing.T) {
	h, _ := islandWithCPU(t)
	if got := putResources(t, h, "proj", `{"cpus":"0.5"}`); got.Resources.CPUs != "0.5" {
		t.Errorf("stored cpus = %q, want 0.5", got.Resources.CPUs)
	}
}
