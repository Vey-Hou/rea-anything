package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"rea-anything/server/internal/store"
)

type sse struct {
	name string
	id   string
	data string
}

func readEvents(body io.Reader, events chan<- sse) {
	defer close(events)
	scanner := bufio.NewScanner(body)
	current := sse{}
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			current.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "id: "):
			current.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			current.data = strings.TrimPrefix(line, "data: ")
		case strings.HasPrefix(line, ":"):
			current = sse{name: "comment"}
		case line == "" && current.name != "":
			events <- current
			current = sse{}
		}
	}
}

func withStream(t *testing.T, f *fixture, jobID, token, lastEventID string, use func(events <-chan sse, code int)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.server.URL+"/api/jobs/"+jobID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Log(err)
		}
	}()
	events := make(chan sse, 64)
	go readEvents(resp.Body, events)
	use(events, resp.StatusCode)
}

func next(t *testing.T, events <-chan sse, want string) sse {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatalf("stream closed while waiting for %s", want)
			}
			if event.name == want {
				return event
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", want)
		}
	}
}

func status(t *testing.T, event sse) statusEvent {
	t.Helper()
	var decoded statusEvent
	if err := json.Unmarshal([]byte(event.data), &decoded); err != nil {
		t.Fatalf("%q: %v", event.data, err)
	}
	return decoded
}

func waitStatus(t *testing.T, events <-chan sse, matches func(statusEvent) bool) statusEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, open := <-events:
			if !open {
				t.Fatal("stream closed before the expected status")
			}
			if event.name == "status" {
				value := status(t, event)
				if matches(value) {
					return value
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for the expected status")
		}
	}
}

func addFinding(t *testing.T, f *fixture, jobID, label string) {
	t.Helper()
	item := store.Finding{Category: "permission", Label: label, Summary: "s", Confidence: "observed", CreatedAt: time.Now(), Evidence: []store.Evidence{{Source: "manifest"}}}
	if _, err := f.api.Store.AddFinding(context.Background(), jobID, item); err != nil {
		t.Fatal(err)
	}
}

func TestStreamFollowsJobFromQueueToCompletion(t *testing.T) {
	f := newFixture(t)
	ahead := f.upload(t, "")
	mine := f.upload(t, ahead.OwnerToken)
	withStream(t, f, mine.JobID, ahead.OwnerToken, "", func(events <-chan sse, code int) {
		followToCompletion(t, f, mine.JobID, events, code)
	})
}

func followToCompletion(t *testing.T, f *fixture, jobID string, events <-chan sse, code int) {
	t.Helper()
	ctx := context.Background()
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if first := status(t, next(t, events, "status")); first.Status != store.StatusQueued || first.QueuePosition != 2 {
		t.Fatalf("%+v", first)
	}
	if _, err := f.api.Store.ClaimNextJob(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if moved := waitStatus(t, events, func(value statusEvent) bool { return value.QueuePosition == 1 }); moved.QueuePosition != 1 {
		t.Fatalf("%+v", moved)
	}
	if _, err := f.api.Store.ClaimNextJob(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if running := waitStatus(t, events, func(value statusEvent) bool { return value.Status == store.StatusRunning }); running.Status != store.StatusRunning || running.QueuePosition != 0 {
		t.Fatalf("%+v", running)
	}
	addFinding(t, f, jobID, "first")
	if got := next(t, events, "finding"); got.id != "1" || !strings.Contains(got.data, `"label":"first"`) {
		t.Fatalf("%+v", got)
	}
	if err := f.api.Store.UpdateProgress(ctx, jobID, 4, 0.01); err != nil {
		t.Fatal(err)
	}
	if progressed := waitStatus(t, events, func(value statusEvent) bool { return value.Steps == 4 }); progressed.Steps != 4 {
		t.Fatalf("%+v", progressed)
	}
	addFinding(t, f, jobID, "second")
	if err := f.api.Store.FinishJob(ctx, jobID, store.Result{Status: store.StatusCompleted, Report: "r", Steps: 5}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := next(t, events, "finding"); got.id != "2" {
		t.Fatalf("%+v", got)
	}
	if done := status(t, next(t, events, "done")); done.Status != store.StatusCompleted || done.Steps != 5 {
		t.Fatalf("%+v", done)
	}
	select {
	case _, open := <-events:
		if open {
			t.Fatal("stream sent more after done")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream not closed after done")
	}
}

func TestStreamResumesAfterLastEventID(t *testing.T) {
	f := newFixture(t)
	created := f.upload(t, "")
	if _, err := f.api.Store.ClaimNextJob(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"one", "two", "three"} {
		addFinding(t, f, created.JobID, label)
	}
	withStream(t, f, created.JobID, created.OwnerToken, "2", func(events <-chan sse, _ int) {
		if got := next(t, events, "finding"); got.id != "3" {
			t.Fatalf("replayed %+v", got)
		}
	})
}

func TestStreamIsOwnerOnlyAndSendsHeartbeats(t *testing.T) {
	f := newFixture(t)
	created := f.upload(t, "")
	withStream(t, f, created.JobID, "", "", func(_ <-chan sse, code int) {
		if code != http.StatusNotFound {
			t.Fatalf("anonymous stream status %d", code)
		}
	})
	withStream(t, f, created.JobID, created.OwnerToken, "", func(events <-chan sse, _ int) {
		next(t, events, "comment")
	})
}

func TestStreamReportsWhatARunningJobIsDoingAndNothingAfterItEnds(t *testing.T) {
	f := newFixture(t)
	created := f.upload(t, "")
	ctx := context.Background()
	if _, err := f.api.Store.ClaimNextJob(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	reading := store.Activity{Tool: "inspect_android_class", Symbol: "org.example.Main", InFlight: true, Calls: 3}
	if err := f.api.Store.SetActivity(ctx, created.JobID, reading, time.Now()); err != nil {
		t.Fatal(err)
	}
	withStream(t, f, created.JobID, created.OwnerToken, "", func(events <-chan sse, _ int) {
		first := next(t, events, "activity")
		if first.data != `{"tool":"inspect_android_class","symbol":"org.example.Main","in_flight":true,"calls":3}` {
			t.Fatalf("%s", first.data)
		}
		if err := f.api.Store.SetActivity(ctx, created.JobID, store.Activity{Tool: "write_overview", Calls: 4}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if second := next(t, events, "activity"); second.data != `{"tool":"write_overview","in_flight":false,"calls":4}` {
			t.Fatalf("%s", second.data)
		}
		if err := f.api.Store.FinishJob(ctx, created.JobID, store.Result{Status: store.StatusCompleted, Report: "r"}, time.Now()); err != nil {
			t.Fatal(err)
		}
		next(t, events, "done")
	})
	if _, known, err := f.api.Store.CurrentActivity(ctx, created.JobID); err != nil || known {
		t.Fatalf("activity must not outlive the run: %v %v", known, err)
	}
	if err := f.api.Store.SetActivity(ctx, created.JobID, reading, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, known, err := f.api.Store.CurrentActivity(ctx, created.JobID); err != nil || known {
		t.Fatalf("a finished job accepts no activity: %v %v", known, err)
	}
	resp, data := f.do(t, http.MethodGet, "/api/jobs/"+created.JobID, created.OwnerToken, "", nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(data), "inspect_android_class") || strings.Contains(string(data), "in_flight") {
		t.Fatalf("activity is not part of the stored result: %s", data)
	}
}

func TestStreamReportsTheSampleTransferBeforeTheModelStarts(t *testing.T) {
	f := newFixture(t)
	created := f.upload(t, "")
	ctx := context.Background()
	if _, err := f.api.Store.ClaimNextJob(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	moving := store.Prep{Phase: store.PrepTransfer, Done: 400, Total: 1000}
	if err := f.api.Store.SetPrep(ctx, created.JobID, moving, time.Now()); err != nil {
		t.Fatal(err)
	}
	withStream(t, f, created.JobID, created.OwnerToken, "", func(events <-chan sse, _ int) {
		if first := next(t, events, "prep"); first.data != `{"phase":"transfer","done":400,"total":1000}` {
			t.Fatalf("%s", first.data)
		}
		if err := f.api.Store.SetPrep(ctx, created.JobID, store.Prep{Phase: store.PrepSandbox, Done: 1000, Total: 1000}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if second := next(t, events, "prep"); second.data != `{"phase":"sandbox","done":1000,"total":1000}` {
			t.Fatalf("%s", second.data)
		}
		if err := f.api.Store.FinishJob(ctx, created.JobID, store.Result{Status: store.StatusCompleted, Report: "r"}, time.Now()); err != nil {
			t.Fatal(err)
		}
		next(t, events, "done")
	})
	if _, known, err := f.api.Store.CurrentPrep(ctx, created.JobID); err != nil || known {
		t.Fatalf("prep must not outlive the run: %v %v", known, err)
	}
}
