package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"rea-anything/server/internal/estimate"
	"rea-anything/server/internal/store"
	"strings"
	"testing"
	"time"
)

func (f *fixture) part(t *testing.T, token, id string, offset int, data []byte) (reply, sessionView) {
	t.Helper()
	f.headers["Upload-Offset"] = fmt.Sprint(offset)
	defer delete(f.headers, "Upload-Offset")
	resp, body := f.do(t, http.MethodPut, "/api/uploads/sessions/"+id, token, "application/octet-stream", bytes.NewReader(data))
	var view sessionView
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusConflict {
		if err := json.Unmarshal(body, &view); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
	}
	return resp, view
}

func (f *fixture) begin(t *testing.T, token, filename string, size int) (reply, sessionView) {
	t.Helper()
	resp, body := f.postJSON(t, "/api/uploads/sessions", token, fmt.Sprintf(`{"filename":%q,"size":%d}`, filename, size))
	var view sessionView
	if resp.StatusCode == http.StatusCreated {
		if err := json.Unmarshal(body, &view); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
	}
	return resp, view
}

func TestUploadInPartsResumesAfterAnInterruptionAndQueuesAJob(t *testing.T) {
	f := newFixture(t)
	if f.headers == nil {
		f.headers = map[string]string{}
	}
	f.api.Uploads.PartBytes = 200
	data := apk(t)
	resp, begun := f.begin(t, "", "big.apk", len(data))
	if resp.StatusCode != http.StatusCreated || begun.OwnerToken == "" || begun.PartBytes != 200 || begun.Received != 0 || begun.Size != int64(len(data)) {
		t.Fatalf("%d %+v", resp.StatusCode, begun)
	}
	token := begun.OwnerToken
	if resp, view := f.part(t, token, begun.UploadID, 0, data[:200]); resp.StatusCode != http.StatusOK || view.Received != 200 {
		t.Fatalf("%d %+v", resp.StatusCode, view)
	}
	if resp, view := f.part(t, token, begun.UploadID, 0, data[:200]); resp.StatusCode != http.StatusConflict || view.Received != 200 {
		t.Fatalf("a repeated part is refused with the real offset: %d %+v", resp.StatusCode, view)
	}
	if resp, _ := f.do(t, http.MethodPost, "/api/uploads/sessions/"+begun.UploadID+"/complete", token, "", nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("completing early: %d", resp.StatusCode)
	}
	resp, body := f.do(t, http.MethodGet, "/api/uploads/sessions/"+begun.UploadID, token, "", nil)
	var resumed sessionView
	if err := json.Unmarshal(body, &resumed); err != nil || resp.StatusCode != http.StatusOK || resumed.Received != 200 || resumed.OwnerToken != "" {
		t.Fatalf("%d %s %v", resp.StatusCode, body, err)
	}
	for offset := 200; offset < len(data); offset += 200 {
		if resp, _ := f.part(t, token, begun.UploadID, offset, data[offset:min(offset+200, len(data))]); resp.StatusCode != http.StatusOK {
			t.Fatalf("part at %d: %d", offset, resp.StatusCode)
		}
	}
	for name, other := range map[string]string{"anonymous": "", "another owner": f.upload(t, "").OwnerToken} {
		if resp, _ := f.do(t, http.MethodGet, "/api/uploads/sessions/"+begun.UploadID, other, "", nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s can see the session: %d", name, resp.StatusCode)
		}
		if resp, _ := f.do(t, http.MethodPost, "/api/uploads/sessions/"+begun.UploadID+"/complete", other, "", nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s can complete the session: %d", name, resp.StatusCode)
		}
	}
	resp, body = f.do(t, http.MethodPost, "/api/uploads/sessions/"+begun.UploadID+"/complete", token, "", nil)
	var created createdView
	if err := json.Unmarshal(body, &created); err != nil || resp.StatusCode != http.StatusCreated || created.JobID == "" || created.Upload.Size != int64(len(data)) || created.Upload.Kind != "apk" || created.Upload.Filename != "big.apk" {
		t.Fatalf("%d %s %v", resp.StatusCode, body, err)
	}
	if resp, _ := f.do(t, http.MethodGet, "/api/jobs/"+created.JobID, token, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("the job is not visible to its owner: %d", resp.StatusCode)
	}
	if resp, _ := f.do(t, http.MethodPost, "/api/uploads/sessions/"+begun.UploadID+"/complete", token, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("completing twice: %d", resp.StatusCode)
	}
}

func TestUploadSessionsAreAdmittedAndBoundedLikeUploads(t *testing.T) {
	f := newFixture(t)
	if f.headers == nil {
		f.headers = map[string]string{}
	}
	for name, body := range map[string]string{
		"not json":      "size=5",
		"unknown field": `{"filename":"a.apk","size":5,"path":"/etc/passwd"}`,
		"no size":       `{"filename":"a.apk"}`,
		"negative size": `{"filename":"a.apk","size":-1}`,
	} {
		if resp, data := f.postJSON(t, "/api/uploads/sessions", "", body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, resp.StatusCode, data)
		}
	}
	if resp, _ := f.begin(t, "", "huge.apk", 1<<30); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("a declared size over the limit is refused before any byte is sent: %d", resp.StatusCode)
	}
	_, first := f.begin(t, "", "a.apk", 500)
	token := first.OwnerToken
	if resp, _ := f.begin(t, token, "b.apk", 500); resp.StatusCode != http.StatusCreated {
		t.Fatalf("%d", resp.StatusCode)
	}
	if resp, _ := f.begin(t, token, "c.apk", 500); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a third unfinished upload: %d", resp.StatusCode)
	}
	if resp, _ := f.part(t, token, first.UploadID, 0, []byte(strings.Repeat("x", 501))); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("more bytes than declared: %d", resp.StatusCode)
	}
	resp, _ := f.do(t, http.MethodPut, "/api/uploads/sessions/"+first.UploadID, token, "application/octet-stream", strings.NewReader("x"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a part without its offset: %d", resp.StatusCode)
	}
	if resp, _ := f.part(t, token, "../../etc/passwd", 0, []byte("x")); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("an id that is a path: %d", resp.StatusCode)
	}
	if _, view := f.part(t, token, first.UploadID, 0, []byte(strings.Repeat("x", 500))); view.Received != 500 {
		t.Fatalf("%+v", view)
	}
	resp, data := f.do(t, http.MethodPost, "/api/uploads/sessions/"+first.UploadID+"/complete", token, "", nil)
	if resp.StatusCode != http.StatusUnsupportedMediaType || !strings.Contains(string(data), "supported") {
		t.Fatalf("a finished upload of an unknown type gets the usual answer: %d %s", resp.StatusCode, data)
	}
	if n := f.stored(t); n != 1 {
		t.Fatalf("only the one unfinished part file may be on disk: %d", n)
	}
	f.api.Limiter.Limits.IPHourly = 3
	f.headers = map[string]string{}
	limited := newFixture(t)
	limited.api.Limiter.Limits.IPHourly = 2
	for i := 0; i < 2; i++ {
		if resp, _ := limited.begin(t, "", "a.apk", 500); resp.StatusCode != http.StatusCreated {
			t.Fatalf("session %d: %d", i, resp.StatusCode)
		}
	}
	if resp, _ := limited.begin(t, "", "a.apk", 500); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("starting sessions counts against the hourly limit, or parts would be free storage: %d", resp.StatusCode)
	}
}

type waitView struct {
	QueuePosition int  `json:"queue_position"`
	WaitSeconds   int  `json:"wait_seconds"`
	OwnKeyWait    *int `json:"own_key_wait_seconds"`
	Expected      struct {
		Low      int  `json:"low"`
		High     int  `json:"high"`
		Measured bool `json:"measured"`
	} `json:"expected"`
	Ahead []struct {
		Kind    string `json:"kind"`
		Low     int    `json:"low"`
		High    int    `json:"high"`
		Running bool   `json:"running"`
	} `json:"ahead"`
}

func (f *fixture) waitOf(t *testing.T, token, id string) waitView {
	t.Helper()
	_, data := f.do(t, http.MethodGet, "/api/jobs/"+id, token, "", nil)
	var view waitView
	if err := json.Unmarshal(data, &view); err != nil {
		t.Fatal(err)
	}
	if view.Ahead == nil {
		t.Fatalf("ahead must be a list, never null: %s", data)
	}
	return view
}

func TestQueuedJobIsToldRoughlyHowLongItWillWait(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	first := f.upload(t, "")
	alone := f.waitOf(t, first.OwnerToken, first.JobID)
	if alone.QueuePosition != 1 || alone.WaitSeconds != 0 || len(alone.Ahead) != 0 {
		t.Fatalf("nothing is ahead of the only job: %+v", alone)
	}
	if alone.Expected.Low != 90 || alone.Expected.High != 180 || alone.Expected.Measured {
		t.Fatalf("with no history the range is the starting value for the kind: %+v", alone.Expected)
	}
	started := f.api.Now()
	if _, err := f.api.Store.ClaimNextJob(ctx, started); err != nil {
		t.Fatal(err)
	}
	second, third := f.upload(t, ""), f.upload(t, "")
	behindRunning := f.waitOf(t, second.OwnerToken, second.JobID)
	if behindRunning.QueuePosition != 1 || behindRunning.WaitSeconds != 150 || len(behindRunning.Ahead) != 1 || !behindRunning.Ahead[0].Running || behindRunning.Ahead[0].Kind != "apk" {
		t.Fatalf("the running job is what the head of the queue waits for: %+v", behindRunning)
	}
	behindBoth := f.waitOf(t, third.OwnerToken, third.JobID)
	if behindBoth.QueuePosition != 2 || behindBoth.WaitSeconds != 270 || len(behindBoth.Ahead) != 2 || behindBoth.Ahead[1].Running {
		t.Fatalf("one running and one queued ahead: %+v", behindBoth)
	}
	f.api.WorkerLanes = estimate.Lanes{Platform: 2}
	if spare := f.waitOf(t, second.OwnerToken, second.JobID); spare.WaitSeconds != 0 {
		t.Fatalf("a free sandbox means no wait: %+v", spare)
	}
	if shorter := f.waitOf(t, third.OwnerToken, third.JobID); shorter.WaitSeconds >= behindBoth.WaitSeconds {
		t.Fatalf("two lanes must shorten the estimate: %d then %d", behindBoth.WaitSeconds, shorter.WaitSeconds)
	}
	f.api.WorkerLanes = estimate.Lanes{Platform: 1}
	if err := f.api.Store.FinishJob(ctx, first.JobID, store.Result{Status: store.StatusCompleted, Report: "r"}, started.Add(100*time.Second)); err != nil {
		t.Fatal(err)
	}
	done := f.waitOf(t, first.OwnerToken, first.JobID)
	if done.WaitSeconds != 0 || done.Expected.High != 0 || len(done.Ahead) != 0 {
		t.Fatalf("a finished job is not waiting and has nothing to expect: %+v", done)
	}
	if one := f.waitOf(t, third.OwnerToken, third.JobID); one.Expected.Measured || one.WaitSeconds != 150 {
		t.Fatalf("one finished run is not enough history: %+v", one)
	}
}

func TestExpectedRangeComesFromFinishedRunsOfTheSameKind(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	at := f.api.Now()
	for _, seconds := range []int{300, 310, 320, 330, 600} {
		done := f.upload(t, "")
		if _, err := f.api.Store.ClaimNextJob(ctx, at); err != nil {
			t.Fatal(err)
		}
		if err := f.api.Store.FinishJob(ctx, done.JobID, store.Result{Status: store.StatusCompleted, Report: "r"}, at.Add(time.Duration(seconds)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	failed := f.upload(t, "")
	if _, err := f.api.Store.ClaimNextJob(ctx, at); err != nil {
		t.Fatal(err)
	}
	if err := f.api.Store.FinishJob(ctx, failed.JobID, store.Result{Status: store.StatusFailed, Error: "x"}, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	waiting := f.upload(t, "")
	view := f.waitOf(t, waiting.OwnerToken, waiting.JobID)
	if !view.Expected.Measured || view.Expected.Low != 330 || view.Expected.High != 600 {
		t.Fatalf("median and ninetieth percentile of completed runs only: %+v", view.Expected)
	}
}

func TestSameFileFromTheSameOwnerReturnsTheEarlierJobUnlessARerunIsAsked(t *testing.T) {
	f := newFixture(t)
	if f.headers == nil {
		f.headers = map[string]string{}
	}
	first := f.upload(t, "")
	token := first.OwnerToken
	f.finish(t, first.JobID)
	post := func(token, path string) (reply, createdView) {
		resp, data := f.postTo(t, path, token, "file", "app.apk", apk(t))
		var created createdView
		if err := json.Unmarshal(data, &created); err != nil {
			t.Fatalf("%s: %v", data, err)
		}
		return resp, created
	}
	resp, again := post(token, "/api/uploads")
	if resp.StatusCode != http.StatusOK || !again.Reused || again.JobID != first.JobID || again.Upload.SHA256 != first.Upload.SHA256 {
		t.Fatalf("%d %+v", resp.StatusCode, again)
	}
	if n := f.stored(t); n != 1 {
		t.Fatalf("the duplicate file was kept: %d files", n)
	}
	resp, forced := post(token, "/api/uploads?rerun=1")
	if resp.StatusCode != http.StatusCreated || forced.Reused || forced.JobID == first.JobID {
		t.Fatalf("a rerun must queue a new job: %d %+v", resp.StatusCode, forced)
	}
	resp, pending := post(token, "/api/uploads")
	if resp.StatusCode != http.StatusOK || pending.JobID != forced.JobID {
		t.Fatalf("the newest job for this file is the one still queued: %d %+v", resp.StatusCode, pending)
	}
	resp, stranger := post("", "/api/uploads")
	if resp.StatusCode != http.StatusCreated || stranger.Reused || stranger.JobID == first.JobID {
		t.Fatalf("another owner must get a new private job: %d %+v", resp.StatusCode, stranger)
	}
	f.api.Uploads.PartBytes = 1 << 20
	data := apk(t)
	_, begun := f.begin(t, token, "again.apk", len(data))
	if resp, _ := f.part(t, token, begun.UploadID, 0, data); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d", resp.StatusCode)
	}
	resp, body := f.do(t, http.MethodPost, "/api/uploads/sessions/"+begun.UploadID+"/complete", token, "", nil)
	var viaParts createdView
	if err := json.Unmarshal(body, &viaParts); err != nil || resp.StatusCode != http.StatusOK || !viaParts.Reused || viaParts.JobID != forced.JobID {
		t.Fatalf("an upload in parts is matched the same way: %d %s %v", resp.StatusCode, body, err)
	}
}

func TestFailedJobIsNotHandedBackAsAResult(t *testing.T) {
	f := newFixture(t)
	first := f.upload(t, "")
	if _, err := f.api.Store.ClaimNextJob(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.api.Store.FinishJob(context.Background(), first.JobID, store.Result{Status: store.StatusFailed, Error: "x"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	resp, data := f.post(t, first.OwnerToken, "file", "app.apk", apk(t))
	var again createdView
	if err := json.Unmarshal(data, &again); err != nil || resp.StatusCode != http.StatusCreated || again.Reused || again.JobID == first.JobID {
		t.Fatalf("%d %s %v", resp.StatusCode, data, err)
	}
}

func TestFailedAnalysisCanBeRetriedByItsOwnerWhileTheFileIsStillThere(t *testing.T) {
	f := newFixture(t)
	first := f.upload(t, "")
	token := first.OwnerToken
	retry := func(token, id string) (reply, createdView) {
		resp, data := f.do(t, http.MethodPost, "/api/jobs/"+id+"/retry", token, "", nil)
		var created createdView
		if resp.StatusCode == http.StatusCreated {
			if err := json.Unmarshal(data, &created); err != nil {
				t.Fatalf("%s: %v", data, err)
			}
		}
		return resp, created
	}
	if resp, _ := retry(token, first.JobID); resp.StatusCode != http.StatusConflict {
		t.Fatalf("a queued job is not retried: %d", resp.StatusCode)
	}
	if _, err := f.api.Store.ClaimNextJob(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if resp, _ := retry(token, first.JobID); resp.StatusCode != http.StatusConflict {
		t.Fatalf("a running job is not retried: %d", resp.StatusCode)
	}
	if err := f.api.Store.FinishJob(context.Background(), first.JobID, store.Result{Status: "timeout", Error: "exceeded 10m0s"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for name, other := range map[string]string{"anonymous": "", "another owner": f.upload(t, "").OwnerToken} {
		if resp, _ := retry(other, first.JobID); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s retried someone else's job: %d", name, resp.StatusCode)
		}
	}
	f.api.Limiter.Limits.OwnerDaily = 2
	resp, second := retry(token, first.JobID)
	if resp.StatusCode != http.StatusCreated || second.JobID == "" || second.JobID == first.JobID || second.Upload.SHA256 != first.Upload.SHA256 {
		t.Fatalf("%d %+v", resp.StatusCode, second)
	}
	if n := f.stored(t); n != 2 {
		t.Fatalf("a retry reuses the stored file instead of copying it: %d files", n)
	}
	job, err := f.api.Store.GetJob(context.Background(), second.JobID)
	if err != nil || job.Status != store.StatusQueued || job.UploadID == "" {
		t.Fatalf("%+v %v", job, err)
	}
	if resp, _ := retry(token, first.JobID); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a retry counts toward the daily allowance like an upload: %d", resp.StatusCode)
	}
}

func TestCompletedAnalysisHasNothingToRetry(t *testing.T) {
	f := newFixture(t)
	done := f.upload(t, "")
	f.finish(t, done.JobID)
	if resp, _ := f.do(t, http.MethodPost, "/api/jobs/"+done.JobID+"/retry", done.OwnerToken, "", nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("%d", resp.StatusCode)
	}
}

func TestRetryIsRefusedOnceTheOriginalFileIsGone(t *testing.T) {
	f := newFixture(t)
	first := f.upload(t, "")
	if _, err := f.api.Store.ClaimNextJob(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.api.Store.FinishJob(context.Background(), first.JobID, store.Result{Status: store.StatusFailed, Error: "x"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	job, err := f.api.Store.GetJob(context.Background(), first.JobID)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := f.api.Store.GetUpload(context.Background(), job.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(saved.Path); err != nil {
		t.Fatal(err)
	}
	resp, data := f.do(t, http.MethodPost, "/api/jobs/"+first.JobID+"/retry", first.OwnerToken, "", nil)
	if resp.StatusCode != http.StatusGone || !strings.Contains(string(data), "upload it again") {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
}

func TestTakenDownFileCannotBeAnalyzedAgain(t *testing.T) {
	f := newFixture(t)
	if f.headers == nil {
		f.headers = map[string]string{}
	}
	published := f.upload(t, "")
	f.finish(t, published.JobID)
	queued := f.upload(t, published.OwnerToken)
	if _, err := f.api.Store.Takedown(context.Background(), published.JobID, time.Now()); err != nil {
		t.Fatal(err)
	}
	stored := f.stored(t)

	_, data := f.do(t, http.MethodGet, "/api/jobs/"+queued.JobID, published.OwnerToken, "", nil)
	var stopped jobView
	if err := json.Unmarshal(data, &stopped); err != nil || stopped.Status != store.StatusFailed || !stopped.TakenDown {
		t.Fatalf("a queued job of the sample is not stopped: %s %v", data, err)
	}
	if resp, _ := f.do(t, http.MethodPost, "/api/jobs/"+queued.JobID+"/retry", published.OwnerToken, "", nil); resp.StatusCode != http.StatusUnavailableForLegalReasons {
		t.Fatalf("the stopped job can be retried: %d", resp.StatusCode)
	}

	for name, token := range map[string]string{"the owner": published.OwnerToken, "a newcomer": ""} {
		for _, path := range []string{"/api/uploads", "/api/uploads?rerun=1"} {
			resp, data := f.postTo(t, path, token, "file", "again.apk", apk(t))
			if resp.StatusCode != http.StatusUnavailableForLegalReasons || !strings.Contains(string(data), takenDownMessage) {
				t.Errorf("%s uploading to %s: %d %s", name, path, resp.StatusCode, data)
			}
		}
	}

	file := apk(t)
	resp, begun := f.begin(t, "", "again.apk", len(file))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("%d", resp.StatusCode)
	}
	if resp, _ := f.part(t, begun.OwnerToken, begun.UploadID, 0, file); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d", resp.StatusCode)
	}
	if resp, _ := f.do(t, http.MethodPost, "/api/uploads/sessions/"+begun.UploadID+"/complete", begun.OwnerToken, "", nil); resp.StatusCode != http.StatusUnavailableForLegalReasons {
		t.Fatalf("an upload in parts is not refused: %d", resp.StatusCode)
	}
	if got := f.stored(t); got != stored {
		t.Fatalf("refused uploads are kept on disk: %d files, had %d", got, stored)
	}
	if _, err := f.api.Store.Restore(context.Background(), published.JobID); err != nil {
		t.Fatal(err)
	}
	if resp, data := f.postTo(t, "/api/uploads?rerun=1", "", "file", "again.apk", apk(t)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("a restored file is still refused: %d %s", resp.StatusCode, data)
	}
}
