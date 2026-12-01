package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

var base = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func seedUpload(t *testing.T, s *Store, id string, expires time.Time) {
	t.Helper()
	seedSample(t, s, id, "abc", expires)
}

func seedSample(t *testing.T, s *Store, id, sha256 string, expires time.Time) {
	t.Helper()
	err := s.CreateUpload(context.Background(), Upload{ID: id, Owner: "owner-a", SHA256: sha256, Filename: "a.apk", Kind: "apk", Size: 10, Path: "/data/" + id, CreatedAt: base, ExpiresAt: expires})
	if err != nil {
		t.Fatal(err)
	}
}

func seedJob(t *testing.T, s *Store, id, upload string, created time.Time) {
	t.Helper()
	if err := s.CreateJob(context.Background(), Job{ID: id, UploadID: upload, Owner: "owner-a", CreatedAt: created}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestUploadRoundTrip(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	got, err := s.GetUpload(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Owner != "owner-a" || got.Size != 10 || !got.ExpiresAt.Equal(base.Add(time.Hour)) || got.DeletedAt != nil {
		t.Fatalf("%+v", got)
	}
	if _, err := s.GetUpload(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestExpiredUploadsSkipActiveJobsAndDeleted(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "idle", base)
	seedUpload(t, s, "busy", base)
	seedUpload(t, s, "fresh", base.Add(time.Hour))
	seedUpload(t, s, "gone", base)
	seedJob(t, s, "j-busy", "busy", base)
	if err := s.MarkUploadDeleted(ctx, "gone", base); err != nil {
		t.Fatal(err)
	}
	expired, err := s.ExpiredUploads(ctx, base.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 1 || expired[0].ID != "idle" {
		t.Fatalf("%+v", expired)
	}
	if err := s.MarkUploadDeleted(ctx, "gone", base); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double delete: %v", err)
	}
}

func TestJobRequiresExistingUpload(t *testing.T) {
	s := open(t)
	if err := s.CreateJob(context.Background(), Job{ID: "j", UploadID: "nope", Owner: "o", CreatedAt: base}, nil); err == nil {
		t.Fatal("job without upload accepted")
	}
}

func TestQueueOrderClaimAndFinish(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	seedJob(t, s, "second", "u1", base.Add(2*time.Second))
	seedJob(t, s, "first", "u1", base.Add(time.Second))
	for id, want := range map[string]int{"first": 1, "second": 2} {
		if got, err := s.QueuePosition(ctx, id); err != nil || got != want {
			t.Fatalf("%s position %d %v", id, got, err)
		}
	}
	claimed, err := s.ClaimNextJob(ctx, base.Add(time.Minute))
	if err != nil || claimed.ID != "first" || claimed.Status != StatusRunning || claimed.StartedAt == nil {
		t.Fatalf("%+v %v", claimed, err)
	}
	if got, err := s.QueuePosition(ctx, "first"); err != nil || got != 0 {
		t.Fatalf("running job position %d %v", got, err)
	}
	if got, err := s.QueuePosition(ctx, "second"); err != nil || got != 1 {
		t.Fatalf("second position %d %v", got, err)
	}
	result := Result{Status: "budget_exceeded", Error: "limit", Report: "partial", SpentUSD: 0.5, Steps: 9}
	if err := s.FinishJob(ctx, "first", result, base.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	done, err := s.GetJob(ctx, "first")
	if err != nil || done.Status != "budget_exceeded" || done.Report != "partial" || done.SpentUSD != 0.5 || done.Steps != 9 || done.FinishedAt == nil {
		t.Fatalf("%+v %v", done, err)
	}
	if err := s.FinishJob(ctx, "first", result, base); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("double finish: %v", err)
	}
	if err := s.FinishJob(ctx, "second", result, base); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("finish of queued job: %v", err)
	}
	if err := s.FinishJob(ctx, "second", Result{Status: StatusRunning}, base); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("finish with running status: %v", err)
	}
}

func TestClaimIsExclusive(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	const jobs = 5
	for i := range jobs {
		seedJob(t, s, string(rune('a'+i)), "u1", base.Add(time.Duration(i)*time.Second))
	}
	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			job, err := s.ClaimNextJob(ctx, base)
			if errors.Is(err, ErrNotFound) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			seen[job.ID]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(seen) != jobs {
		t.Fatalf("claimed %v", seen)
	}
	for id, count := range seen {
		if count != 1 {
			t.Errorf("%s claimed %d times", id, count)
		}
	}
}

func TestFailRunningJobs(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	seedJob(t, s, "a", "u1", base)
	seedJob(t, s, "b", "u1", base.Add(time.Second))
	if _, err := s.ClaimNextJob(ctx, base); err != nil {
		t.Fatal(err)
	}
	failed, err := s.FailRunningJobs(ctx, "worker restarted", base)
	if err != nil || failed != 1 {
		t.Fatalf("%d %v", failed, err)
	}
	a, _ := s.GetJob(ctx, "a")
	b, _ := s.GetJob(ctx, "b")
	if a.Status != StatusFailed || a.Error != "worker restarted" || b.Status != StatusQueued {
		t.Fatalf("a=%+v b=%+v", a, b)
	}
}

func TestFindingsAreSequencedPerJob(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	seedJob(t, s, "j1", "u1", base)
	seedJob(t, s, "j2", "u1", base)
	finding := Finding{Category: "permission", Label: "WAKE_LOCK", Summary: "s", Confidence: "observed", CreatedAt: base, Evidence: []Evidence{{Source: "manifest", Detail: "d"}}}
	for _, want := range []int{1, 2, 3} {
		if seq, err := s.AddFinding(ctx, "j1", finding); err != nil || seq != want {
			t.Fatalf("seq %d %v", seq, err)
		}
	}
	if seq, err := s.AddFinding(ctx, "j2", finding); err != nil || seq != 1 {
		t.Fatalf("other job seq %d %v", seq, err)
	}
	later, err := s.Findings(ctx, "j1", 1)
	if err != nil || len(later) != 2 || later[0].Seq != 2 || later[0].Evidence[0].Source != "manifest" || !later[0].CreatedAt.Equal(base) {
		t.Fatalf("%+v %v", later, err)
	}
	if _, err := s.AddFinding(ctx, "missing", finding); err == nil {
		t.Fatal("finding for unknown job accepted")
	}
}

func TestProgressOnlyUpdatesRunningJobs(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	seedJob(t, s, "j", "u1", base)
	if err := s.UpdateProgress(ctx, "j", 1, 0.1); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("queued job progressed: %v", err)
	}
	if _, err := s.ClaimNextJob(ctx, base); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateProgress(ctx, "j", 3, 0.25); err != nil {
		t.Fatal(err)
	}
	job, err := s.GetJob(ctx, "j")
	if err != nil || job.Steps != 3 || job.SpentUSD != 0.25 {
		t.Fatalf("%+v %v", job, err)
	}
}

func TestConcurrentOpenOnFreshDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			s, err := Open(context.Background(), path)
			if err != nil {
				t.Error(err)
				return
			}
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestUserKeyIsStoredSealedAndTakenOnce(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	if err := s.CreateJob(ctx, Job{ID: "byok", UploadID: "u1", Owner: "owner-a", CreatedAt: base}, []byte("sealed-bytes")); err != nil {
		t.Fatal(err)
	}
	seedJob(t, s, "plain", "u1", base.Add(time.Second))
	byok, _ := s.GetJob(ctx, "byok")
	plain, _ := s.GetJob(ctx, "plain")
	if byok.KeySource != KeyUser || plain.KeySource != KeyPlatform {
		t.Fatalf("%q %q", byok.KeySource, plain.KeySource)
	}
	sealed, err := s.TakeJobKey(ctx, "byok")
	if err != nil || string(sealed) != "sealed-bytes" {
		t.Fatalf("%q %v", sealed, err)
	}
	if _, err := s.TakeJobKey(ctx, "byok"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("key taken twice: %v", err)
	}
	if _, err := s.TakeJobKey(ctx, "plain"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("platform job has a key: %v", err)
	}
}

func TestOrphanKeysAreDeleted(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	for i, id := range []string{"ran", "waiting"} {
		if err := s.CreateJob(ctx, Job{ID: id, UploadID: "u1", Owner: "o", CreatedAt: base.Add(time.Duration(i) * time.Second)}, []byte("k")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ClaimNextJob(ctx, base); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FailRunningJobs(ctx, "restart", base); err != nil {
		t.Fatal(err)
	}
	removed, err := s.DeleteOrphanKeys(ctx)
	if err != nil || removed != 1 {
		t.Fatalf("%d %v", removed, err)
	}
	if _, err := s.TakeJobKey(ctx, "waiting"); err != nil {
		t.Fatalf("queued job lost its key: %v", err)
	}
}

func TestCountsAndRateEvents(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	seedJob(t, s, "a", "u1", base)
	seedJob(t, s, "b", "u1", base.Add(time.Second))
	if _, err := s.ClaimNextJob(ctx, base); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ActiveJobs(ctx, "owner-a"); err != nil || n != 2 {
		t.Fatalf("active %d %v", n, err)
	}
	if n, err := s.ActiveJobs(ctx, "nobody"); err != nil || n != 0 {
		t.Fatalf("active %d %v", n, err)
	}
	if n, err := s.QueuedJobs(ctx); err != nil || n != 1 {
		t.Fatalf("queued %d %v", n, err)
	}
	for _, offset := range []time.Duration{0, time.Minute, 2 * time.Hour} {
		if err := s.RecordEvent(ctx, "ip:x", base.Add(offset)); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.EventsSince(ctx, "ip:x", base.Add(30*time.Second)); err != nil || n != 2 {
		t.Fatalf("events %d %v", n, err)
	}
	if n, err := s.EventsSince(ctx, "ip:y", base.Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("events %d %v", n, err)
	}
	if err := s.PruneEvents(ctx, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.EventsSince(ctx, "ip:x", base.Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("after prune %d %v", n, err)
	}
}

func TestOverviewAndRedactionCountAreStored(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	seedJob(t, s, "j", "u1", base)
	if err := s.SetOverview(ctx, "j", `{"a":1}`); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("overview on queued job: %v", err)
	}
	if _, err := s.ClaimNextJob(ctx, base); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOverview(ctx, "j", `{"a":1}`); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, "j", Result{Status: StatusCompleted, Redactions: 4}, base); err != nil {
		t.Fatal(err)
	}
	job, err := s.GetJob(ctx, "j")
	if err != nil || job.Overview != `{"a":1}` || job.Redactions != 4 {
		t.Fatalf("%+v %v", job, err)
	}
}

func complete(t *testing.T, s *Store, at time.Time) {
	t.Helper()
	ctx := context.Background()
	job, err := s.ClaimNextJob(ctx, at)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, job.ID, Result{Status: StatusCompleted}, at); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteJobRemovesEverythingOfAnUnpublishedJob(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "u1", base.Add(time.Hour))
	seedUpload(t, s, "u2", base.Add(time.Hour))
	if err := s.CreateJob(ctx, Job{ID: "j1", UploadID: "u1", Owner: "owner-a", CreatedAt: base}, []byte("sealed")); err != nil {
		t.Fatal(err)
	}
	seedJob(t, s, "j2", "u2", base.Add(time.Second))
	seedJob(t, s, "j3", "u2", base.Add(2*time.Second))

	if _, err := s.DeleteJob(ctx, "j1", "owner-b", base); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another owner: %v", err)
	}
	if _, err := s.DeleteJob(ctx, "missing", "owner-a", base); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing job: %v", err)
	}

	claimed, err := s.ClaimNextJob(ctx, base)
	if err != nil || claimed.ID != "j1" {
		t.Fatalf("%+v %v", claimed, err)
	}
	if _, err := s.DeleteJob(ctx, "j1", "owner-a", base); !errors.Is(err, ErrJobRunning) {
		t.Fatalf("running job: %v", err)
	}
	if _, err := s.AddFinding(ctx, "j1", Finding{Category: "network", Label: "l", Summary: "s", Evidence: []Evidence{{Source: "x"}}, Confidence: "observed", CreatedAt: base}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, "j1", Result{Status: StatusFailed, Error: "the analysis sandbox failed"}, base); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO reports (job_id, reason, created_at) VALUES ('j1', 'kept from before reports moved to GitHub', 0)`); err != nil {
		t.Fatal(err)
	}

	orphan, err := s.DeleteJob(ctx, "j1", "owner-a", base)
	if err != nil || orphan == nil || orphan.ID != "u1" || orphan.ExpiresAt.After(base) {
		t.Fatalf("%+v %v", orphan, err)
	}
	if _, err := s.GetJob(ctx, "j1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("job survived: %v", err)
	}
	for table, column := range map[string]string{"findings": "job_id", "job_keys": "job_id", "reports": "job_id"} {
		left, err := s.count(ctx, "count", `SELECT COUNT(*) FROM `+table+` WHERE `+column+` = ?`, "j1")
		if err != nil || left != 0 {
			t.Fatalf("%s rows left: %d %v", table, left, err)
		}
	}
	if err := s.DeleteUpload(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetUpload(ctx, "u1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("upload survived: %v", err)
	}

	if _, err := s.ClaimNextJob(ctx, base); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, "j2", Result{Status: StatusCompleted}, base); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteJob(ctx, "j2", "owner-b", base); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another owner deleted a private job: %v", err)
	}
	shared, err := s.DeleteJob(ctx, "j3", "owner-a", base)
	if err != nil || shared != nil {
		t.Fatalf("upload still used by j2: %+v %v", shared, err)
	}
	if err := s.DeleteUpload(ctx, "u2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted an upload a job still needs: %v", err)
	}
	if kept, err := s.GetUpload(ctx, "u2"); err != nil {
		t.Fatalf("%+v %v", kept, err)
	}
}

func TestTakedownStopsQueuedJobsOfTheSample(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedSample(t, s, "first", "bad sample", base.Add(time.Hour))
	seedSample(t, s, "again", "bad sample", base.Add(time.Hour))
	seedSample(t, s, "clean", "good sample", base.Add(time.Hour))
	seedJob(t, s, "j-first", "first", base)
	seedJob(t, s, "j-again", "again", base.Add(time.Second))
	seedJob(t, s, "j-clean", "clean", base.Add(2*time.Second))
	complete(t, s, base.Add(time.Minute))
	if _, err := s.Takedown(ctx, "j-first", base.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	stopped, err := s.GetJob(ctx, "j-again")
	if err != nil || stopped.Status != StatusFailed || !stopped.TakenDown || stopped.FinishedAt == nil || stopped.Error == "" {
		t.Fatalf("a queued job of the sample still waits to run: %+v %v", stopped, err)
	}
	claimed, err := s.ClaimNextJob(ctx, base.Add(3*time.Minute))
	if err != nil || claimed.ID != "j-clean" {
		t.Fatalf("%+v %v", claimed, err)
	}
	if first, err := s.GetJob(ctx, "j-first"); err != nil || first.Status != StatusCompleted {
		t.Fatalf("a finished job keeps its status: %+v %v", first, err)
	}
}

func TestQueueAroundListsRunningThenQueuedAndRunTimesStayInTheirBucket(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	big := Upload{ID: "big", Owner: "owner-b", SHA256: "big", Filename: "b", Kind: "elf", Size: 50 << 20, Path: "/data/big", CreatedAt: base, ExpiresAt: base.Add(time.Hour)}
	if err := s.CreateUpload(ctx, big); err != nil {
		t.Fatal(err)
	}
	seedUpload(t, s, "small", base.Add(time.Hour))
	seedJob(t, s, "done", "small", base)
	seedJob(t, s, "running", "big", base.Add(time.Second))
	seedJob(t, s, "second", "small", base.Add(2*time.Second))
	seedJob(t, s, "third", "big", base.Add(3*time.Second))
	seedJob(t, s, "later", "small", base.Add(4*time.Second))
	if _, err := s.ClaimNextJob(ctx, base.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, "done", Result{Status: StatusCompleted, Report: "r"}, base.Add(130*time.Second)); err != nil {
		t.Fatal(err)
	}
	started := base.Add(140 * time.Second)
	if _, err := s.ClaimNextJob(ctx, started); err != nil {
		t.Fatal(err)
	}
	ahead, err := s.QueueAround(ctx, "third")
	if err != nil {
		t.Fatal(err)
	}
	if len(ahead) != 3 || !ahead[0].Running || ahead[0].Kind != "elf" || ahead[0].Size != 50<<20 || !ahead[0].StartedAt.Equal(started) ||
		ahead[1].Running || ahead[1].Kind != "apk" || !ahead[1].Earlier || ahead[2].Running || ahead[2].Earlier || ahead[0].OwnKey {
		t.Fatalf("running first, then queued in order with earlier ones marked, never the job itself: %+v", ahead)
	}
	for _, id := range []string{"running", "done", "missing"} {
		if none, err := s.QueueAround(ctx, id); err != nil || len(none) != 0 {
			t.Fatalf("%s is not queued, so nothing is ahead of it: %+v %v", id, none, err)
		}
	}
	if err := s.FinishJob(ctx, "running", Result{Status: "timeout", Error: "ran out of time"}, started.Add(900*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimNextJob(ctx, started); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, "second", Result{Status: StatusFailed, Error: "x"}, started.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if slow, err := s.RunSeconds(ctx, "elf", 40<<20, 1<<62, 10); err != nil || len(slow) != 1 || slow[0] != 900 {
		t.Fatalf("a run that hit a limit is the slowest kind of run and belongs in the history: %v %v", slow, err)
	}
	small, err := s.RunSeconds(ctx, "apk", -1, 8<<20, 10)
	if err != nil || len(small) != 1 || small[0] != 120 {
		t.Fatalf("%v %v", small, err)
	}
	for _, miss := range []struct {
		kind        string
		above, upTo int64
	}{{"elf", -1, 8 << 20}, {"apk", 8 << 20, 40 << 20}} {
		if got, err := s.RunSeconds(ctx, miss.kind, miss.above, miss.upTo, 10); err != nil || len(got) != 0 {
			t.Fatalf("another kind or size tier has its own history: %v %v", got, err)
		}
	}
}

func TestQueueNowListsRunningThenQueuedAndEveryoneIsAheadOfANewUpload(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedUpload(t, s, "small", base.Add(time.Hour))
	seedJob(t, s, "done", "small", base)
	seedJob(t, s, "running", "small", base.Add(time.Second))
	seedJob(t, s, "waiting", "small", base.Add(2*time.Second))
	if all, err := s.QueueNow(ctx); err != nil || len(all) != 3 {
		t.Fatalf("three queued jobs: %+v %v", all, err)
	}
	if _, err := s.ClaimNextJob(ctx, base.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishJob(ctx, "done", Result{Status: StatusCompleted, Report: "r"}, base.Add(8*time.Second)); err != nil {
		t.Fatal(err)
	}
	started := base.Add(10 * time.Second)
	if _, err := s.ClaimNextJob(ctx, started); err != nil {
		t.Fatal(err)
	}
	queue, err := s.QueueNow(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(queue) != 2 || !queue[0].Running || !queue[0].StartedAt.Equal(started) || queue[1].Running {
		t.Fatalf("running first, then queued, finished ones left out: %+v", queue)
	}
	for _, item := range queue {
		if !item.Earlier || item.Kind != "apk" {
			t.Fatalf("every listed job is ahead of a new upload: %+v", item)
		}
	}
}

func TestACompletedAnalysisReleasesItsSampleButAFailedOneKeepsItForRetry(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	expires := base.Add(6 * time.Hour)
	seedUpload(t, s, "done", expires)
	seedUpload(t, s, "broke", expires)
	seedJob(t, s, "j-done", "done", base)
	seedJob(t, s, "j-broke", "broke", base.Add(time.Second))
	finished := base.Add(10 * time.Minute)
	for _, outcome := range []struct{ job, status string }{{"j-done", StatusCompleted}, {"j-broke", StatusFailed}} {
		if _, err := s.ClaimNextJob(ctx, base); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishJob(ctx, outcome.job, Result{Status: outcome.status}, finished); err != nil {
			t.Fatal(err)
		}
	}
	if done, _ := s.GetUpload(ctx, "done"); !done.ExpiresAt.Equal(finished) {
		t.Fatalf("the completed analysis no longer needs its sample: %v", done.ExpiresAt)
	}
	if broke, _ := s.GetUpload(ctx, "broke"); !broke.ExpiresAt.Equal(expires) {
		t.Fatalf("a failed analysis can be retried until the usual expiry: %v", broke.ExpiresAt)
	}
	expired, err := s.ExpiredUploads(ctx, finished)
	if err != nil || len(expired) != 1 || expired[0].ID != "done" {
		t.Fatalf("%+v %v", expired, err)
	}
}

func TestPurgeDeletesEveryJobOfATakenDownSampleAndKeepsItBlocked(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	seedSample(t, s, "first", "bad sample", base.Add(time.Hour))
	seedSample(t, s, "again", "bad sample", base.Add(time.Hour))
	seedSample(t, s, "clean", "good sample", base.Add(time.Hour))
	seedJob(t, s, "j-first", "first", base)
	seedJob(t, s, "j-again", "again", base.Add(time.Second))
	seedJob(t, s, "j-clean", "clean", base.Add(2*time.Second))
	complete(t, s, base.Add(time.Minute))
	if _, err := s.Purge(ctx, "j-first", base); !errors.Is(err, ErrNotTakenDown) {
		t.Fatalf("a sample that is not taken down was purged: %v", err)
	}
	if _, err := s.ClaimNextJob(ctx, base.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Takedown(ctx, "j-first", base.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Purge(ctx, "j-first", base); !errors.Is(err, ErrJobRunning) {
		t.Fatalf("a sample with a running analysis was purged: %v", err)
	}
	if err := s.FinishJob(ctx, "j-again", Result{Status: StatusFailed, Error: "x"}, base.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	purged, err := s.Purge(ctx, "j-first", base.Add(4*time.Minute))
	if err != nil || purged.SHA256 != "bad sample" || purged.Jobs != 2 {
		t.Fatalf("%+v %v", purged, err)
	}
	for _, id := range []string{"j-first", "j-again"} {
		if _, err := s.GetJob(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s is still stored: %v", id, err)
		}
	}
	for _, table := range jobRecordTables {
		var left int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE job_id IN ('j-first', 'j-again')`).Scan(&left); err != nil || left != 0 {
			t.Fatalf("%s keeps %d rows: %v", table, left, err)
		}
	}
	if upload, err := s.GetUpload(ctx, "first"); err != nil || upload.ExpiresAt.After(base.Add(4*time.Minute)) {
		t.Fatalf("the sample file is not due for deletion: %+v %v", upload, err)
	}
	if taken, err := s.SampleTakenDown(ctx, "bad sample"); err != nil || !taken {
		t.Fatalf("a purged sample is no longer blocked: %v %v", taken, err)
	}
	if clean, err := s.GetJob(ctx, "j-clean"); err != nil || clean.Status != StatusQueued {
		t.Fatalf("another sample was touched: %+v %v", clean, err)
	}
	if _, err := s.Purge(ctx, "j-first", base.Add(5*time.Minute)); err != nil {
		t.Fatalf("purging twice: %v", err)
	}
}
