package reconcile

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rationislabs/anastasis/internal/lb"
	"github.com/rationislabs/anastasis/internal/runtime"
	"github.com/rationislabs/anastasis/internal/state"
)

// recEngine is a fake Podman that answers from a route table ("METHOD
// /path" without the version prefix; anything else gets 200 {}) and counts
// the calls, so a test can see what the controller asked the engine to do.
type recEngine struct {
	mu     sync.Mutex
	calls  map[string]int
	routes map[string]string
}

var apiVersion = regexp.MustCompile(`^/v[0-9.]+`)

func newRecEngine(t *testing.T, routes map[string]string) (*runtime.Runtime, *recEngine) {
	t.Helper()
	dir, err := os.MkdirTemp("", "rc") // short path: unix socket names max out near 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	e := &recEngine{calls: map[string]int{}, routes: routes}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + apiVersion.ReplaceAllString(r.URL.Path, "")
		e.mu.Lock()
		e.calls[key]++
		body, ok := e.routes[key]
		e.mu.Unlock()
		switch {
		case ok:
			io.WriteString(w, body)
		case strings.HasSuffix(key, "/containers/json"):
			io.WriteString(w, "[]")
		case strings.HasSuffix(key, "/containers/create"):
			io.WriteString(w, `{"Id":"new"}`)
		default:
			io.WriteString(w, "{}")
		}
	}))
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	rt, _ := runtime.New(sock)
	return rt, e
}

func (e *recEngine) count(key string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[key]
}

// running starts a controller on a fresh store and returns it with a
// compose.json for project "t" (one "web" service).
func running(t *testing.T, rt *runtime.Runtime) (*Controller, *state.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := state.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	path := filepath.Join(dir, "compose.json")
	if err := os.WriteFile(path, []byte(`{"name": "t", "services": {"web": {"image": "x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(store, rt, lb.New(""))
	t.Cleanup(c.lb.Shutdown)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go c.Run(ctx)
	return c, store, path
}

func desired(t *testing.T, c *Controller) int {
	t.Helper()
	st := c.Status("t")
	if len(st.Services) != 1 {
		t.Fatalf("status = %+v", st)
	}
	return st.Services[0].Desired
}

// Up, scale, restart and down each run on the loop and are reflected in
// Status by the time the call returns.
func TestControllerUpScaleRestartDown(t *testing.T) {
	rt, eng := newRecEngine(t, nil)
	c, store, path := running(t, rt)
	ctx := context.Background()

	name, err := c.Up(ctx, path, nil)
	if err != nil || name != "t" {
		t.Fatalf("up: %q %v", name, err)
	}
	if desired(t, c) != 1 || eng.count("POST /containers/create") == 0 {
		t.Fatalf("after up: desired %d, creates %d", desired(t, c), eng.count("POST /containers/create"))
	}
	if st := c.Status("other"); len(st.Services) != 0 {
		t.Fatalf("status for another project = %+v", st)
	}
	if eng.count("POST /images/create") != 0 {
		t.Fatal("pulled an image the engine already has")
	}

	if err := c.Scale(ctx, "t", map[string]int{"web": 3}); err != nil || desired(t, c) != 3 {
		t.Fatalf("scale: %v, desired %d", err, desired(t, c))
	}
	if err := c.Scale(ctx, "t", map[string]int{"nope": 1}); err == nil || desired(t, c) != 3 {
		t.Fatalf("scaling an unknown service: %v, desired %d", err, desired(t, c))
	}

	if err := c.RolloutRestart(ctx, "t", "web"); err != nil {
		t.Fatal(err)
	}
	if eng.count("POST /images/create") == 0 {
		t.Fatal("rollout restart did not re-pull the image")
	}

	if err := c.Down(ctx, "t", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Get("t"); ok {
		t.Fatal("project still registered after down")
	}
	if st := c.Status("t"); len(st.Services) != 0 {
		t.Fatalf("status after down = %+v", st)
	}
	if eng.count("DELETE /networks/anastasis-t") != 1 {
		t.Fatal("network not removed")
	}
	if err := c.Down(ctx, "t", false); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("second down: %v", err)
	}
}

// Down drains every replica the engine reports for the project.
func TestDownRemovesTheProjectsReplicas(t *testing.T) {
	rt, eng := newRecEngine(t, map[string]string{
		"GET /containers/json": `[{"Id":"a"}]`,
		"GET /containers/a/json": `{"Id":"a","Name":"/t-web-1","Config":{"Labels":{"anastasis.project":"t",
			"anastasis.service":"web","anastasis.hash":"old"}},"State":{"Status":"running"}}`,
	})
	c, _, path := running(t, rt)
	ctx := context.Background()
	if _, err := c.Up(ctx, path, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Down(ctx, "t", false); err != nil {
		t.Fatal(err)
	}
	if eng.count("POST /containers/a/stop") == 0 || eng.count("DELETE /containers/a") == 0 {
		t.Fatalf("replica a not drained: %v", eng.calls)
	}
}

// A caller that gives up does not wait for a loop that is not listening.
func TestDoGivesUpWithItsCaller(t *testing.T) {
	c := New(nil, nil, nil) // never Run
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Scale(ctx, "t", map[string]int{"web": 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

// When the engine's event stream ends, the loop still gets a pass soon.
func TestWatchEventsPokesWhenTheStreamEnds(t *testing.T) {
	rt, _ := newRecEngine(t, map[string]string{"GET /events": ""})
	c := New(nil, rt, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.watchEvents(ctx)
	select {
	case <-c.poke:
	case <-time.After(5 * time.Second):
		t.Fatal("no pass after the event stream ended")
	}
}

// An event about one of anastasis's containers wakes the loop at once.
func TestWatchEventsPokesOnOurEvent(t *testing.T) {
	rt, _ := newRecEngine(t, map[string]string{
		"GET /events": `{"Type":"container","Action":"die","Actor":{"ID":"a","Attributes":{"anastasis.project":"t"}}}`,
	})
	c := New(nil, rt, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	go c.watchEvents(ctx)
	select {
	case <-c.poke:
		if time.Since(start) > 900*time.Millisecond {
			t.Fatal("the die event did not wake the loop before the reconnect poke")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no pass after a die event")
	}
}
