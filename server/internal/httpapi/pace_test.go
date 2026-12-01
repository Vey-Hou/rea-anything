package httpapi

import (
	"io"
	"mime/multipart"
	"net/http"
	"testing"
	"time"

	"rea-anything/server/internal/queue"
)

func TestStalledUploadIsCutOffAndHoldsNothing(t *testing.T) {
	f := newFixture(t)
	f.api.BodyPace = BodyPace{Grace: 200 * time.Millisecond, FloorPerSecond: 1 << 20}
	f.api.Limiter.Limits = queue.Limits{MaxQueued: 50, OwnerActive: 50, OwnerDaily: 50, IPHourly: 1, IPPlatformDaily: 500}
	reader, writer := io.Pipe()
	form := multipart.NewWriter(writer)
	stall := make(chan struct{})
	go func() {
		part, err := form.CreateFormFile("file", "app.apk")
		if err == nil {
			_, err = part.Write(apk(t)[:10])
		}
		<-stall
		writer.CloseWithError(err)
	}()
	defer close(stall)
	req, err := http.NewRequest(http.MethodPost, f.server.URL+"/api/uploads", reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	started := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if resp.StatusCode < 400 {
			t.Fatalf("a stalled upload was accepted: %d", resp.StatusCode)
		}
	}
	if waited := time.Since(started); waited > 5*time.Second {
		t.Fatalf("the stalled upload held its connection for %v", waited)
	}
	if n := f.stored(t); n != 0 {
		t.Fatalf("%d files stored for a stalled upload", n)
	}
	if resp, data := f.post(t, "", "file", "app.apk", apk(t)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("the stalled upload still holds the address's only slot: %d %s", resp.StatusCode, data)
	}
}

func TestOwnerCannotFinishTwoSessionsIntoTwoActiveJobs(t *testing.T) {
	f := newFixture(t)
	f.headers = map[string]string{}
	f.api.Limiter.Limits = queue.Limits{MaxQueued: 50, OwnerActive: 1, OwnerDaily: 50, IPHourly: 500, IPPlatformDaily: 500}
	data := apk(t)
	resp, first := f.begin(t, "", "a.apk", len(data))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("%d", resp.StatusCode)
	}
	token := first.OwnerToken
	resp, second := f.begin(t, token, "b.apk", len(data))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("%d", resp.StatusCode)
	}
	for _, id := range []string{first.UploadID, second.UploadID} {
		if resp, _ := f.part(t, token, id, 0, data); resp.StatusCode != http.StatusOK {
			t.Fatalf("part: %d", resp.StatusCode)
		}
	}
	if resp, body := f.do(t, http.MethodPost, "/api/uploads/sessions/"+first.UploadID+"/complete", token, "", nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("first: %d %s", resp.StatusCode, body)
	}
	resp, body := f.do(t, http.MethodPost, "/api/uploads/sessions/"+second.UploadID+"/complete?rerun=1", token, "", nil)
	if resp.StatusCode != http.StatusTooManyRequests || resp.RetryAfter == "" {
		t.Fatalf("second session became a second active job: %d %s", resp.StatusCode, body)
	}
	if resp, _ := f.do(t, http.MethodGet, "/api/uploads/sessions/"+second.UploadID, token, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("a refused finish must leave the session to try again later: %d", resp.StatusCode)
	}
}
