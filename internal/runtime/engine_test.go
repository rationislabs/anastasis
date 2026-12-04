package runtime

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rationislabs/anastasis/internal/model"
)

// fakeEngine is a Podman API on a unix socket that answers from a route
// table ("METHOD /path" without the version prefix) and records each call.
// Unknown routes answer 200 {}.
type fakeEngine struct {
	mu     sync.Mutex
	calls  []string
	routes map[string]reply
}

type reply struct {
	status int
	body   string
}

var versionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

func newEngine(t *testing.T, routes map[string]reply) (*Runtime, *fakeEngine) {
	t.Helper()
	dir, err := os.MkdirTemp("", "rt") // short path: unix socket names max out near 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeEngine{routes: routes}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		key := r.Method + " " + versionPrefix.ReplaceAllString(r.URL.Path, "")
		f.mu.Lock()
		f.calls = append(f.calls, key)
		rep, ok := f.routes[key]
		f.mu.Unlock()
		if !ok {
			rep = reply{http.StatusOK, "{}"}
		}
		w.WriteHeader(rep.status)
		io.WriteString(w, rep.body)
	}))
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	rt, _ := New(sock)
	return rt, f
}

func (f *fakeEngine) called(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.calls, key)
}

var gone = reply{http.StatusNotFound, `{"message":"no such object"}`}

func TestRemoveIgnoresAContainerAlreadyGone(t *testing.T) {
	rt, f := newEngine(t, map[string]reply{
		"POST /containers/a/stop": gone,
		"DELETE /containers/a":    gone,
	})
	if err := rt.Remove(context.Background(), "a", time.Second); err != nil {
		t.Fatalf("a container removed in the meantime is not an error: %v", err)
	}
	if !f.called("POST /containers/a/stop") || !f.called("DELETE /containers/a") {
		t.Fatalf("calls = %v", f.calls)
	}
}

func TestRemoveReportsAnEngineFailure(t *testing.T) {
	rt, f := newEngine(t, map[string]reply{
		"POST /containers/a/stop": {http.StatusInternalServerError, `{"message":"boom"}`},
	})
	err := rt.Remove(context.Background(), "a", time.Second)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	if f.called("DELETE /containers/a") {
		t.Fatal("deleted a container that failed to stop")
	}
}

// A replica that is created but cannot start must not be left behind: the
// next pass would count it and never create a working one.
func TestCreateRemovesAReplicaThatFailsToStart(t *testing.T) {
	rt, f := newEngine(t, map[string]reply{
		"POST /containers/create":    {http.StatusCreated, `{"Id":"abc"}`},
		"POST /containers/abc/start": {http.StatusInternalServerError, `{"message":"port in use"}`},
	})
	svc := model.Service{Project: "p", Name: "web", Config: model.Config{Image: "x"}}
	if _, err := rt.Create(context.Background(), svc, "h"); err == nil || !strings.Contains(err.Error(), "port in use") {
		t.Fatalf("err = %v", err)
	}
	if !f.called("DELETE /containers/abc") {
		t.Fatalf("the failed replica was kept; calls = %v", f.calls)
	}
}

func TestCreateNamesTheReplicaAfterItsService(t *testing.T) {
	rt, _ := newEngine(t, map[string]reply{
		"POST /containers/create": {http.StatusCreated, `{"Id":"abc"}`},
	})
	svc := model.Service{Project: "p", Name: "web", Config: model.Config{Image: "x"}}
	name, err := rt.Create(context.Background(), svc, "h")
	if err != nil || !regexp.MustCompile(`^p-web-[0-9a-f]{4}$`).MatchString(name) {
		t.Fatalf("name %q, err %v", name, err)
	}
}

func TestPullSkipsAPresentImageUnlessForced(t *testing.T) {
	rt, f := newEngine(t, map[string]reply{"POST /images/create": {http.StatusOK, `{"status":"done"}`}})
	if err := rt.Pull(context.Background(), "x:1", false); err != nil {
		t.Fatal(err)
	}
	if f.called("POST /images/create") {
		t.Fatal("pulled an image that is already present")
	}
	if err := rt.Pull(context.Background(), "x:1", true); err != nil || !f.called("POST /images/create") {
		t.Fatalf("forced pull did not pull: %v", err)
	}
}

func TestPullReportsAnErrorInsideTheProgressStream(t *testing.T) {
	rt, _ := newEngine(t, map[string]reply{
		"GET /images/x:1/json": gone,
		"POST /images/create":  {http.StatusOK, `{"status":"pulling"}{"error":"manifest unknown"}`},
	})
	if err := rt.Pull(context.Background(), "x:1", false); err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureNetworkCreatesOnlyAMissingNetwork(t *testing.T) {
	rt, f := newEngine(t, nil)
	if err := rt.EnsureNetwork(context.Background(), "p"); err != nil || f.called("POST /networks/create") {
		t.Fatalf("an existing network was created again: %v %v", err, f.calls)
	}
	rt, f = newEngine(t, map[string]reply{"GET /networks/anastasis-p": gone})
	if err := rt.EnsureNetwork(context.Background(), "p"); err != nil || !f.called("POST /networks/create") {
		t.Fatalf("a missing network was not created: %v %v", err, f.calls)
	}
}

func TestRemovingAMissingNetworkOrVolumeIsNotAnError(t *testing.T) {
	rt, _ := newEngine(t, map[string]reply{
		"DELETE /networks/anastasis-p": gone,
		"DELETE /volumes/data":         gone,
	})
	if err := rt.RemoveNetwork(context.Background(), "p"); err != nil {
		t.Fatal(err)
	}
	if err := rt.RemoveVolume(context.Background(), "data"); err != nil {
		t.Fatal(err)
	}
	rt, _ = newEngine(t, map[string]reply{"DELETE /volumes/data": {http.StatusConflict, `{"message":"volume in use"}`}})
	if err := rt.RemoveVolume(context.Background(), "data"); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("a volume in use: %v", err)
	}
}

func TestLogsSayWhyTheyAreMissing(t *testing.T) {
	rt, _ := newEngine(t, map[string]reply{
		"GET /containers/a/logs": {http.StatusOK, "  last words\n"},
		"GET /containers/b/logs": gone,
	})
	if got := rt.Logs(context.Background(), "a", 10); got != "last words" {
		t.Fatalf("logs = %q", got)
	}
	if got := rt.Logs(context.Background(), "b", 10); !strings.HasPrefix(got, "logs unavailable: ") {
		t.Fatalf("logs = %q", got)
	}
}

func TestStatsWithoutCPUTimeIsAnError(t *testing.T) {
	rt, _ := newEngine(t, map[string]reply{
		"GET /containers/a/stats": {http.StatusOK, `{"read":"2026-12-03T10:00:00Z","cpu_stats":{"cpu_usage":{"total_usage":0}}}`},
		"GET /containers/b/stats": {http.StatusOK, `{"read":"2026-12-03T10:00:00Z","cpu_stats":{"cpu_usage":{"total_usage":1500000000}}}`},
	})
	if _, _, err := rt.Stats(context.Background(), "a"); err == nil || !strings.Contains(err.Error(), "cgroup v2") {
		t.Fatalf("err = %v", err)
	}
	cpu, read, err := rt.Stats(context.Background(), "b")
	if err != nil || cpu != 1500*time.Millisecond || read.IsZero() {
		t.Fatalf("cpu %v read %v err %v", cpu, read, err)
	}
}

func TestListSkipsAContainerRemovedSinceTheListCall(t *testing.T) {
	rt, _ := newEngine(t, map[string]reply{
		"GET /containers/json":   {http.StatusOK, `[{"Id":"a"},{"Id":"b"}]`},
		"GET /containers/a/json": gone,
		"GET /containers/b/json": {http.StatusOK, `{"Id":"b","Name":"/p-web-1234",
			"Config":{"Labels":{"anastasis.project":"p","anastasis.service":"web","anastasis.hash":"h"}},
			"State":{"Status":"running","StartedAt":"2026-12-03T10:00:00Z"},
			"NetworkSettings":{"Ports":{"80/tcp":[{"HostIp":"127.0.0.1","HostPort":"40001"}]}}}`},
	})
	got, err := rt.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	reps := got["p"]
	if len(got) != 1 || len(reps) != 1 {
		t.Fatalf("list = %+v", got)
	}
	r := reps[0]
	if r.ID != "b" || r.Name != "p-web-1234" || r.Service != "web" || r.Hash != "h" || r.HostPort != 40001 || r.Started.IsZero() {
		t.Fatalf("replica = %+v", r)
	}
}

func TestListFailsWhenTheEngineDoes(t *testing.T) {
	rt, _ := newEngine(t, map[string]reply{
		"GET /containers/json":   {http.StatusOK, `[{"Id":"a"}]`},
		"GET /containers/a/json": {http.StatusInternalServerError, `{"message":"db locked"}`},
	})
	if _, err := rt.List(context.Background()); err == nil || !strings.Contains(err.Error(), "db locked") {
		t.Fatalf("err = %v", err)
	}
}

func TestEventsStreamsUntilTheEngineCloses(t *testing.T) {
	rt, _ := newEngine(t, map[string]reply{
		"GET /events": {http.StatusOK, `{"Type":"container","Action":"start","Actor":{"ID":"a","Attributes":{"anastasis.project":"p"}}}`},
	})
	msgs, errs := rt.Events(context.Background())
	select {
	case e := <-msgs:
		if !Ours(e) || e.Action != "start" {
			t.Fatalf("event = %+v", e)
		}
	case err := <-errs:
		t.Fatalf("no event, err %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	select {
	case err := <-errs:
		if err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the end of the stream was not reported")
	}
}
