package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeDocker struct {
	mu          sync.Mutex
	calls       []string
	createBody  map[string]any
	createName  string
	frames      [][2]string
	hold        chan struct{}
	exitCode    int
	oomKilled   bool
	failCreate  bool
	failStart   bool
	listed      string
	listQuery   url.Values
	removeQuery url.Values
}

func frame(stream byte, payload string) []byte {
	header := make([]byte, frameHeaderBytes)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	return append(header, payload...)
}

func (f *fakeDocker) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeDocker) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, apiPrefix)
	f.record(r.Method + " " + path)
	switch {
	case r.Method == http.MethodPost && path == "/containers/create":
		if f.failCreate {
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
			return
		}
		f.createName = r.URL.Query().Get("name")
		if err := json.NewDecoder(r.Body).Decode(&f.createBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"Id":"c1"}`)
	case r.Method == http.MethodPost && path == "/containers/c1/start":
		if f.failStart {
			http.Error(w, `{"message":"runtime not found"}`, http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && path == "/containers/c1/logs":
		w.WriteHeader(http.StatusOK)
		for _, item := range f.frames {
			stream := byte(streamStdout)
			if item[0] == "stderr" {
				stream = streamStderr
			}
			_, _ = w.Write(frame(stream, item[1]))
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		if f.hold != nil {
			select {
			case <-f.hold:
			case <-r.Context().Done():
			}
		}
	case r.Method == http.MethodPost && path == "/containers/c1/kill":
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && path == "/containers/c1/wait":
		_ = json.NewEncoder(w).Encode(map[string]int{"StatusCode": f.exitCode})
	case r.Method == http.MethodGet && path == "/containers/c1/json":
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "c1", "State": map[string]any{"Status": "exited", "OOMKilled": f.oomKilled}})
	case r.Method == http.MethodDelete && path == "/containers/c1":
		f.removeQuery = r.URL.Query()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && path == "/containers/json":
		f.listQuery = r.URL.Query()
		_, _ = io.WriteString(w, f.listed)
	default:
		http.NotFound(w, r)
	}
}

func validSpec() Spec {
	return Spec{
		Name: "rea-job-1", Image: "rea-runner", Command: []string{"dsh", "--profile", "headless", "task"},
		Env: []string{"DEEPSEEK_API_KEY=secret-value"}, SamplePath: "/data/uploads/abc", SampleTarget: "/in/sample.apk",
		Network: "bridge", Runtime: "runsc", MemoryBytes: 4 << 30, CPUs: 2, PIDs: 512, Labels: map[string]string{"job": "1"},
	}
}

func start(t *testing.T, fake *fakeDocker) *Docker {
	t.Helper()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	return NewDockerAt(server.URL, server.Client())
}

func collect(lines *[]string) func(io.Reader) {
	return func(stdout io.Reader) {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			*lines = append(*lines, scanner.Text())
		}
	}
}

func TestRunStreamsStdoutAndCleansUp(t *testing.T) {
	fake := &fakeDocker{exitCode: 0, frames: [][2]string{{"stdout", "{\"a\":1}\n{\"b\""}, {"stderr", "rea log line\n"}, {"stdout", ":2}\n"}}}
	var lines []string
	exit, err := start(t, fake).Run(context.Background(), validSpec(), collect(&lines))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(lines, "|") != `{"a":1}|{"b":2}` {
		t.Fatalf("lines %v", lines)
	}
	if exit.Code != 0 || exit.OutOfMemory || exit.Diagnostics != "rea log line\n" {
		t.Fatalf("%+v", exit)
	}
	calls := fake.seen()
	if calls[len(calls)-1] != "DELETE /containers/c1" || !slices.Contains(calls, "POST /containers/c1/wait") {
		t.Fatalf("calls %v", calls)
	}
}

func TestCreateRequestIsHardened(t *testing.T) {
	fake := &fakeDocker{}
	if _, err := start(t, fake).Run(context.Background(), validSpec(), func(r io.Reader) { _, _ = io.Copy(io.Discard, r) }); err != nil {
		t.Fatal(err)
	}
	body := fake.createBody
	host := body["HostConfig"].(map[string]any)
	checks := map[string]bool{
		"name":             fake.createName == "rea-job-1",
		"non-root user":    body["User"] == runnerUser,
		"read-only root":   host["ReadonlyRootfs"] == true,
		"not privileged":   host["Privileged"] == false,
		"init":             host["Init"] == true,
		"caps dropped":     len(host["CapDrop"].([]any)) == 1 && host["CapDrop"].([]any)[0] == "ALL",
		"no new privs":     host["SecurityOpt"].([]any)[0] == "no-new-privileges",
		"memory":           host["Memory"] == float64(4<<30) && host["MemorySwap"] == float64(4<<30),
		"cpu":              host["NanoCpus"] == float64(2*nanoCPUsPerCPU),
		"pids":             host["PidsLimit"] == float64(512),
		"runtime":          host["Runtime"] == "runsc",
		"network":          host["NetworkMode"] == "bridge",
		"sample read-only": host["Binds"].([]any)[0] == "/data/uploads/abc:/in/sample.apk:ro" && len(host["Binds"].([]any)) == 1,
		"no scratch":       len(host["Mounts"].([]any)) == 0,
		"no restart":       host["RestartPolicy"].(map[string]any)["Name"] == "no",
		"no stdin or tty":  body["OpenStdin"] == false && body["Tty"] == false,
		"entrypoint":       body["Entrypoint"].([]any)[0] == "dsh" && len(body["Cmd"].([]any)) == 3,
	}
	for name, ok := range checks {
		if !ok {
			t.Errorf("%s not enforced: %v", name, body)
		}
	}
	for path, options := range host["Tmpfs"].(map[string]any) {
		if !strings.Contains(options.(string), "noexec") || !strings.Contains(options.(string), "nosuid") {
			t.Errorf("tmpfs %s options %v", path, options)
		}
	}
}

func TestEarlyStopKillsAndRemoves(t *testing.T) {
	fake := &fakeDocker{hold: make(chan struct{}), exitCode: 137, frames: [][2]string{{"stdout", "first\nsecond\n"}}}
	defer close(fake.hold)
	started := time.Now()
	exit, err := start(t, fake).Run(context.Background(), validSpec(), func(stdout io.Reader) {
		reader := bufio.NewReader(stdout)
		if _, err := reader.ReadString('\n'); err != nil {
			t.Error(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if exit.Code != 137 || time.Since(started) > 10*time.Second {
		t.Fatalf("%+v after %s", exit, time.Since(started))
	}
	calls := fake.seen()
	if !slices.Contains(calls, "POST /containers/c1/kill") || calls[len(calls)-1] != "DELETE /containers/c1" {
		t.Fatalf("calls %v", calls)
	}
}

func TestContextTimeoutStopsTheRun(t *testing.T) {
	fake := &fakeDocker{hold: make(chan struct{})}
	defer close(fake.hold)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, _ = start(t, fake).Run(ctx, validSpec(), func(r io.Reader) { _, _ = io.Copy(io.Discard, r) })
	if time.Since(started) > 10*time.Second {
		t.Fatalf("not stopped: %s", time.Since(started))
	}
	calls := fake.seen()
	if !slices.Contains(calls, "POST /containers/c1/kill") || calls[len(calls)-1] != "DELETE /containers/c1" {
		t.Fatalf("calls %v", calls)
	}
}

func TestFailuresDoNotLeakEnvironmentAndStillCleanUp(t *testing.T) {
	fake := &fakeDocker{failCreate: true}
	_, err := start(t, fake).Run(context.Background(), validSpec(), func(io.Reader) { t.Error("handler ran") })
	if err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("create failure: %v", err)
	}
	fake = &fakeDocker{failStart: true}
	_, err = start(t, fake).Run(context.Background(), validSpec(), func(io.Reader) { t.Error("handler ran") })
	if err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("start failure: %v", err)
	}
	calls := fake.seen()
	if calls[len(calls)-1] != "DELETE /containers/c1" {
		t.Fatalf("container not removed after failed start: %v", calls)
	}
}

func TestInvalidSpecsAreRejectedBeforeAnyCall(t *testing.T) {
	mutations := map[string]func(*Spec){
		"no image":   func(s *Spec) { s.Image = "" },
		"no command": func(s *Spec) { s.Command = nil },
		"no sample":  func(s *Spec) { s.SamplePath = "" },
		"no memory":  func(s *Spec) { s.MemoryBytes = 0 },
		"no pids":    func(s *Spec) { s.PIDs = 0 },
		"no network": func(s *Spec) { s.Network = "" },
	}
	for name, mutate := range mutations {
		fake := &fakeDocker{}
		spec := validSpec()
		mutate(&spec)
		if _, err := start(t, fake).Run(context.Background(), spec, func(io.Reader) {}); err == nil {
			t.Errorf("%s accepted", name)
		}
		if len(fake.seen()) != 0 {
			t.Errorf("%s reached docker: %v", name, fake.seen())
		}
	}
}

func TestDockerHostSchemes(t *testing.T) {
	fake := &fakeDocker{}
	server := httptest.NewServer(fake)
	defer server.Close()
	docker, err := NewDockerHost("tcp://" + strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := docker.Run(context.Background(), validSpec(), func(r io.Reader) { _, _ = io.Copy(io.Discard, r) }); err != nil {
		t.Fatal(err)
	}
	if _, err := NewDockerHost("unix:///var/run/docker.sock"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "http://docker:2375", "docker:2375", "ssh://host"} {
		if _, err := NewDockerHost(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestDiagnosticsKeepTheEndOfWhatTheContainerSaid(t *testing.T) {
	var kept cappedBuffer
	for i := 0; i < 5; i++ {
		if _, err := kept.Write(bytes.Repeat([]byte{byte('a' + i)}, maxDiagnostics/2)); err != nil {
			t.Fatal(err)
		}
	}
	const ending = "THE REASON IT DIED"
	if _, err := kept.Write([]byte(ending)); err != nil {
		t.Fatal(err)
	}
	if len(kept.data) != maxDiagnostics || !bytes.HasSuffix(kept.data, []byte(ending)) || bytes.ContainsAny(kept.data, "abc") {
		t.Fatalf("kept %d bytes ending %q", len(kept.data), kept.data[len(kept.data)-20:])
	}
}

func TestScratchIsAnAnonymousVolumeThatGoesAwayWithTheContainer(t *testing.T) {
	mounts := scratchMounts("/scratch")
	if len(mounts) != 1 || mounts[0]["Type"] != "volume" || mounts[0]["Target"] != "/scratch" {
		t.Fatalf("%v", mounts)
	}
	if _, named := mounts[0]["Source"]; named {
		t.Fatal("a named volume would outlive the job and be shared between jobs")
	}
	if len(scratchMounts("")) != 0 {
		t.Fatal("no scratch was asked for")
	}
}

func TestRunReportsAContainerKilledForMemory(t *testing.T) {
	fake := &fakeDocker{exitCode: 137, oomKilled: true}
	var lines []string
	exit, err := start(t, fake).Run(context.Background(), validSpec(), collect(&lines))
	if err != nil {
		t.Fatal(err)
	}
	if exit.Code != 137 || !exit.OutOfMemory {
		t.Fatalf("%+v", exit)
	}
	calls := fake.seen()
	if calls[len(calls)-1] != "DELETE /containers/c1" || !slices.Contains(calls, "GET /containers/c1/json") {
		t.Fatalf("inspect must happen before removal: %v", calls)
	}
}

func TestExitCode137AloneIsNotOutOfMemory(t *testing.T) {
	exit, err := start(t, &fakeDocker{exitCode: 137}).Run(context.Background(), validSpec(), func(io.Reader) {})
	if err != nil || exit.OutOfMemory {
		t.Fatalf("a kill is not an out-of-memory kill: %+v %v", exit, err)
	}
}

func TestLabeledListsEveryStateAndTrustsOnlyWellFormedMatches(t *testing.T) {
	id := strings.Repeat("ab", 32)
	fake := &fakeDocker{listed: `[
		{"Id":"` + id + `","Labels":{"app":"rea-anything","job":"j1"}},
		{"Id":"../../images/x","Labels":{"app":"rea-anything","job":"j2"}},
		{"Id":"` + strings.Repeat("cd", 32) + `","Labels":{"app":"other"}}
	]`}
	found, err := start(t, fake).Labeled(context.Background(), "app", "rea-anything")
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ID != id || found[0].Labels["job"] != "j1" {
		t.Fatalf("%+v", found)
	}
	if fake.listQuery.Get("all") != "1" || fake.listQuery.Get("filters") != `{"label":["app=rea-anything"]}` {
		t.Fatalf("stopped containers hold volumes too, and only ours are asked for: %v", fake.listQuery)
	}
}

func TestRemoveTakesTheVolumesWithTheContainer(t *testing.T) {
	fake := &fakeDocker{}
	if err := start(t, fake).Remove("c1"); err != nil {
		t.Fatal(err)
	}
	if calls := fake.seen(); !slices.Equal(calls, []string{"DELETE /containers/c1"}) {
		t.Fatalf("%v", calls)
	}
	if fake.removeQuery.Get("v") != "1" || fake.removeQuery.Get("force") != "1" {
		t.Fatalf("a running leftover is stopped and its scratch volume removed: %v", fake.removeQuery)
	}
}
