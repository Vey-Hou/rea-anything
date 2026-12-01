package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"rea-anything/server/internal/cost"
	"rea-anything/server/internal/dshrun"
	"rea-anything/server/internal/keys"
	"rea-anything/server/internal/origin"
	"rea-anything/server/internal/profile"
	"rea-anything/server/internal/sandbox"
	"rea-anything/server/internal/store"
)

const (
	testKey    = "sk-test-secret"
	goodInput  = `{"category":"permission","label":"WAKE_LOCK","summary":"Keeps the screen on.","confidence":"observed","evidence":[{"source":"AndroidManifest.xml"}]}`
	badInput   = `{"category":"exploit","label":"x","summary":"y","confidence":"observed","evidence":[{"source":"z"}]}`
	stepEvent  = `{"type":"status","phase":"step_end","usage":{"inputTokens":1000000,"outputTokens":0}}`
	finalEvent = `{"type":"final","text":"# Report"}`
)

type fakeSandbox struct {
	script  [][]string
	exits   []sandbox.Exit
	lines   []string
	exit    sandbox.Exit
	err     error
	block   bool
	specs   []sandbox.Spec
	stopped bool
}

func (f *fakeSandbox) Run(ctx context.Context, spec sandbox.Spec, handle func(io.Reader)) (sandbox.Exit, error) {
	f.specs = append(f.specs, spec)
	lines, exit := f.lines, f.exit
	if run := len(f.specs) - 1; run < len(f.script) {
		lines = f.script[run]
		if run < len(f.exits) {
			exit = f.exits[run]
		}
	}
	reader, writer := io.Pipe()
	go func() {
		for _, line := range lines {
			if _, err := io.WriteString(writer, line+"\n"); err != nil {
				f.stopped = true
				return
			}
		}
		if f.block {
			<-ctx.Done()
		}
		_ = writer.Close()
	}()
	handle(reader)
	_ = reader.Close()
	return exit, f.err
}

func call(id, input string) string {
	return fmt.Sprintf(`{"type":"tool_call","callId":%q,"tool":"mcp__findings__emit_finding","input":%s}`, id, input)
}

func result(id, status string) string {
	return fmt.Sprintf(`{"type":"tool_result","callId":%q,"status":%q,"result":"recorded"}`, id, status)
}

type harness struct {
	worker *Worker
	box    *fakeSandbox
	logs   *strings.Builder
	sample string
}

func newHarness(t *testing.T, box *fakeSandbox) *harness {
	t.Helper()
	root := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(root, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	sample := filepath.Join(root, "sample")
	if err := os.WriteFile(sample, []byte("apk"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &strings.Builder{}
	sealer, err := keys.NewSealer(strings.Repeat("cd", keys.SecretBytes))
	if err != nil {
		t.Fatal(err)
	}
	w := &Worker{
		Store: db, Sandbox: box,
		Rates: func(context.Context) (cost.Rates, error) {
			return cost.Rates{Model: "m", PromptUSDPerMTok: 0.1, CacheReadUSDPerMTok: 0.1, CompletionUSDPerMTok: 0.1}, nil
		},
		Ledger:     cost.OpenLedger(filepath.Join(root, "spend.jsonl")),
		CostLimits: cost.Limits{RunUSD: 0.5, TotalUSD: 2},
		RunLimits:  dshrun.Limits{MaxSteps: 50, MaxTokens: 1 << 40, Timeout: 5 * time.Second},
		Image:      "rea-runner", Network: "bridge", MemoryBytes: 1 << 30, CPUs: 1, PIDs: 64,
		APIKey: testKey, Sealer: sealer, UserLedger: cost.OpenLedger(filepath.Join(root, "user-spend.jsonl")), UserLimits: cost.Limits{RunUSD: 0.5, TotalUSD: 1000},
		Concurrency: 1, Poll: 10 * time.Millisecond, Log: log.New(logs, "", 0), Now: time.Now,
	}
	return &harness{worker: w, box: box, logs: logs, sample: sample}
}

func (h *harness) enqueue(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	if _, err := h.worker.Store.GetUpload(ctx, "u"); errors.Is(err, store.ErrNotFound) {
		upload := store.Upload{ID: "u", Owner: "o", SHA256: "s", Filename: "f.apk", Kind: "apk", Size: 3, Path: h.sample, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
		if err := h.worker.Store.CreateUpload(ctx, upload); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.worker.Store.CreateJob(ctx, store.Job{ID: id, UploadID: "u", Owner: "o", CreatedAt: now}, nil); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) runOne(t *testing.T, id string) store.Job {
	t.Helper()
	h.enqueue(t, id)
	ctx := context.Background()
	job, err := h.worker.Store.ClaimNextJob(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	h.worker.process(ctx, job, h.worker.Sandbox)
	done, err := h.worker.Store.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

func TestCompletedJobStoresValidatedFindingsAndReport(t *testing.T) {
	box := &fakeSandbox{lines: []string{
		call("a", goodInput), result("a", "completed"),
		stepEvent,
		call("b", badInput), result("b", "completed"),
		call("c", goodInput), result("c", "error"),
		`{"type":"tool_call","callId":"d","tool":"mcp__rea__inspect_android_package","input":` + goodInput + `}`, result("d", "completed"),
		result("ghost", "completed"),
		call("e", goodInput), result("e", "completed"),
		stepEvent, finalEvent,
	}}
	h := newHarness(t, box)
	job := h.runOne(t, "j1")
	if job.Status != store.StatusCompleted || job.Report != "# Report" || job.Steps != 2 || job.SpentUSD < 0.199 || job.Error != "" {
		t.Fatalf("%+v", job)
	}
	findings, err := h.worker.Store.Findings(context.Background(), "j1", 0)
	if err != nil || len(findings) != 2 || findings[1].Seq != 2 || findings[0].Label != "WAKE_LOCK" {
		t.Fatalf("%+v %v", findings, err)
	}
	if place := findings[0].Evidence[0].Origin; place == nil || *place != (origin.Origin{Kind: origin.KindFile, Key: "AndroidManifest.xml"}) {
		t.Fatalf("the evidence must carry where it came from: %+v", place)
	}
	spec := box.specs[0]
	if spec.Name != "rea-job-j1" || spec.SamplePath != h.sample || spec.SampleTarget != "/in/sample.apk" || spec.WorkingDir != "/etc/runner/profiles/apk" || spec.Env[0] != "DEEPSEEK_API_KEY="+testKey {
		t.Fatalf("%+v", spec)
	}
	if strings.Contains(h.logs.String(), testKey) {
		t.Fatalf("log leaks the key: %s", h.logs.String())
	}
}

func TestBudgetBreachStopsEarlyAndKeepsFindings(t *testing.T) {
	lines := []string{call("a", goodInput), result("a", "completed")}
	for range 10 {
		lines = append(lines, stepEvent)
	}
	lines = append(lines, call("late", goodInput), result("late", "completed"), finalEvent)
	box := &fakeSandbox{lines: lines, block: true}
	h := newHarness(t, box)
	job := h.runOne(t, "j1")
	if job.Status != dshrun.StatusBudgetExceeded || job.Steps != 5 || job.Report != "" {
		t.Fatalf("%+v", job)
	}
	findings, err := h.worker.Store.Findings(context.Background(), "j1", 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("%+v %v", findings, err)
	}
}

func TestExhaustedPlatformBudgetRefusesToStart(t *testing.T) {
	box := &fakeSandbox{}
	h := newHarness(t, box)
	if err := h.worker.Ledger.Append(cost.Entry{Time: time.Now(), Task: "earlier", Model: "m", CostUSD: 2}); err != nil {
		t.Fatal(err)
	}
	job := h.runOne(t, "j1")
	if job.Status != dshrun.StatusBudgetExceeded || len(box.specs) != 0 {
		t.Fatalf("%+v specs %d", job, len(box.specs))
	}
}

func TestTimeout(t *testing.T) {
	box := &fakeSandbox{lines: []string{stepEvent}, block: true}
	h := newHarness(t, box)
	h.worker.RunLimits.Timeout = 150 * time.Millisecond
	job := h.runKind(t, "j1", "jar", 100)
	if job.Status != dshrun.StatusTimeout || job.Steps != 1 {
		t.Fatalf("%+v", job)
	}
}

func TestSandboxFailuresAreReportedWithoutInternals(t *testing.T) {
	cases := map[string]*fakeSandbox{
		"engine error": {err: errors.New("docker: status 500: secret path /var/lib/x")},
		"non-zero":     {lines: []string{stepEvent}, exit: sandbox.Exit{Code: 1, Diagnostics: "stack trace"}},
	}
	for name, box := range cases {
		h := newHarness(t, box)
		job := h.runOne(t, "j1")
		if job.Status != store.StatusFailed || strings.Contains(job.Error, "secret") || strings.Contains(job.Error, "stack") || job.Error == "" {
			t.Errorf("%s: %+v", name, job)
		}
	}
}

func TestMissingSampleAndPricingFailures(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	h.enqueue(t, "j1")
	ctx := context.Background()
	if err := h.worker.Store.MarkUploadDeleted(ctx, "u", time.Now()); err != nil {
		t.Fatal(err)
	}
	job, err := h.worker.Store.ClaimNextJob(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	h.worker.process(ctx, job, h.worker.Sandbox)
	done, _ := h.worker.Store.GetJob(ctx, "j1")
	if done.Status != store.StatusFailed || len(h.box.specs) != 0 {
		t.Fatalf("%+v", done)
	}

	h = newHarness(t, &fakeSandbox{})
	h.worker.Rates = func(context.Context) (cost.Rates, error) { return cost.Rates{}, errors.New("deepseek down") }
	done = h.runOne(t, "j2")
	if done.Status != store.StatusFailed || len(h.box.specs) != 0 || strings.Contains(done.Error, "deepseek") {
		t.Fatalf("%+v", done)
	}
}

func TestRunDrainsQueueInOrderAndStops(t *testing.T) {
	box := &fakeSandbox{lines: []string{stepEvent, finalEvent}}
	h := newHarness(t, box)
	h.enqueue(t, "first")
	time.Sleep(2 * time.Millisecond)
	h.enqueue(t, "second")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.worker.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		job, err := h.worker.Store.GetJob(context.Background(), "second")
		if err == nil && job.Status == store.StatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue not drained: %+v %v", job, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(box.specs) != 2 || box.specs[0].Name != "rea-job-first" {
		t.Fatalf("%+v", box.specs)
	}
}

func TestRunRejectsIncompleteConfiguration(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	h.worker.APIKey = ""
	if err := h.worker.Run(context.Background()); err == nil {
		t.Fatal("missing key accepted")
	}
}

func TestSecretsAreRedactedBeforeStorage(t *testing.T) {
	leaky := `{"category":"risk","label":"Embedded key AKIAIOSFODNN7EXAMPLE","summary":"Backend at 10.1.2.3:8080 with password = \"S3cretPassw0rd!\" and ` + testKey + `","confidence":"observed","evidence":[{"source":"com.app.Config ghp_abcdefghijklmnopqrstuvwxyz0123456789","detail":"mail ops@example.com"}]}`
	report := `{"type":"final","text":"Key sk-proj-abcdefghijklmnopqrstuvwx and ` + testKey + ` found; calls https://user:hunter2pass@api.example.com"}`
	box := &fakeSandbox{lines: []string{call("a", leaky), result("a", "completed"), stepEvent, report}}
	h := newHarness(t, box)
	job := h.runOne(t, "j1")
	findings, err := h.worker.Store.Findings(context.Background(), "j1", 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("%+v %v", findings, err)
	}
	f := findings[0]
	stored := strings.Join([]string{f.Label, f.Summary, f.Evidence[0].Source, f.Evidence[0].Detail, job.Report}, "\n")
	for _, secret := range []string{"AKIAIOSFODNN7EXAMPLE", "S3cretPassw0rd!", testKey, "ghp_abcdefghijklmnopqrstuvwxyz0123456789", "ops@example.com", "sk-proj-abcdefghijklmnopqrstuvwx", "hunter2pass"} {
		if strings.Contains(stored, secret) {
			t.Errorf("%q reached storage: %s", secret, stored)
		}
	}
	if !strings.Contains(f.Label, "Embedded key [redacted:aws-key]") || !strings.Contains(f.Evidence[0].Source, "com.app.Config") {
		t.Errorf("context lost: %+v", f)
	}
	if !strings.Contains(f.Summary, "Backend at 10.1.2.3:8080") || !strings.Contains(job.Report, "@api.example.com") {
		t.Errorf("network addresses are evidence and must be kept: %s", stored)
	}
	if place := f.Evidence[0].Origin; place == nil || *place != (origin.Origin{Kind: origin.KindClass, Key: "com.app.Config"}) {
		t.Errorf("the origin must come from the redacted source: %+v", place)
	}
}

func TestOriginNeverCarriesASecretThatWasTheWholeSource(t *testing.T) {
	leaky := `{"category":"risk","label":"Key in source","summary":"The source field itself is a secret.","confidence":"observed","evidence":[{"source":"ghp_abcdefghijklmnopqrstuvwxyz0123456789"},{"source":"config/ghp_abcdefghijklmnopqrstuvwxyz0123456789.json"},{"source":"` + testKey + `.Loader#load"}]}`
	box := &fakeSandbox{lines: []string{call("a", leaky), result("a", "completed"), stepEvent, finalEvent}}
	h := newHarness(t, box)
	h.runOne(t, "j1")
	findings, err := h.worker.Store.Findings(context.Background(), "j1", 0)
	if err != nil || len(findings) != 1 || len(findings[0].Evidence) != 3 {
		t.Fatalf("%+v %v", findings, err)
	}
	for _, item := range findings[0].Evidence {
		if item.Origin == nil || item.Origin.Key == "" {
			t.Fatalf("missing origin: %+v", item)
		}
		for _, secret := range []string{"ghp_abcdefghijklmnopqrstuvwxyz0123456789", testKey} {
			if strings.Contains(item.Origin.Key, secret) || strings.Contains(item.Source, secret) {
				t.Errorf("%q reached storage through %+v", secret, item)
			}
		}
	}
}

const ownKey = "sk-own-key-abcdefghijklmnop"

func (h *harness) enqueueWithKey(t *testing.T, id string, sealed []byte) store.Job {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	upload := store.Upload{ID: "u-" + id, Owner: "o", SHA256: "s", Filename: "f.apk", Kind: "apk", Size: 3, Path: h.sample, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := h.worker.Store.CreateUpload(ctx, upload); err != nil {
		t.Fatal(err)
	}
	if err := h.worker.Store.CreateJob(ctx, store.Job{ID: id, UploadID: upload.ID, Owner: "o", CreatedAt: now}, sealed); err != nil {
		t.Fatal(err)
	}
	job, err := h.worker.Store.ClaimNextJob(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	h.worker.process(ctx, job, h.worker.Sandbox)
	done, err := h.worker.Store.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

func TestUserKeyJobUsesThatKeyAndASeparateLedger(t *testing.T) {
	leak := `{"type":"final","text":"model echoed ` + ownKey + `"}`
	box := &fakeSandbox{lines: []string{stepEvent, leak}}
	h := newHarness(t, box)
	sealed, err := h.worker.Sealer.Seal(ownKey, "byok")
	if err != nil {
		t.Fatal(err)
	}
	job := h.enqueueWithKey(t, "byok", sealed)
	if job.Status != store.StatusCompleted || strings.Contains(job.Report, ownKey) {
		t.Fatalf("%+v", job)
	}
	if box.specs[0].Env[0] != "DEEPSEEK_API_KEY="+ownKey {
		t.Fatalf("sandbox got %q", box.specs[0].Env)
	}
	if strings.Contains(h.logs.String(), ownKey) {
		t.Fatal("log leaks the user key")
	}
	platform, err := h.worker.Ledger.Total()
	if err != nil || platform != 0 {
		t.Fatalf("platform ledger charged %v %v", platform, err)
	}
	user, err := h.worker.UserLedger.Total()
	if err != nil || user <= 0 {
		t.Fatalf("user ledger %v %v", user, err)
	}
	if _, err := h.worker.Store.TakeJobKey(context.Background(), "byok"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("sealed key kept after the run: %v", err)
	}
}

func TestUserKeyJobIgnoresExhaustedPlatformBudget(t *testing.T) {
	box := &fakeSandbox{lines: []string{stepEvent, finalEvent}}
	h := newHarness(t, box)
	if err := h.worker.Ledger.Append(cost.Entry{Time: time.Now(), Task: "earlier", Model: "m", CostUSD: 2}); err != nil {
		t.Fatal(err)
	}
	sealed, err := h.worker.Sealer.Seal(ownKey, "byok")
	if err != nil {
		t.Fatal(err)
	}
	if job := h.enqueueWithKey(t, "byok", sealed); job.Status != store.StatusCompleted {
		t.Fatalf("%+v", job)
	}
}

func TestUnusableUserKeyNeverFallsBackToPlatformKey(t *testing.T) {
	cases := map[string]func(h *harness) []byte{
		"sealed for another job": func(h *harness) []byte {
			sealed, err := h.worker.Sealer.Seal(ownKey, "someone-else")
			if err != nil {
				t.Fatal(err)
			}
			return sealed
		},
		"garbage": func(*harness) []byte { return []byte("garbage-not-a-sealed-key-blob-000000") },
		"sealer disabled": func(h *harness) []byte {
			sealed, err := h.worker.Sealer.Seal(ownKey, "byok")
			if err != nil {
				t.Fatal(err)
			}
			h.worker.Sealer = nil
			return sealed
		},
	}
	for name, build := range cases {
		box := &fakeSandbox{lines: []string{stepEvent, finalEvent}}
		h := newHarness(t, box)
		job := h.enqueueWithKey(t, "byok", build(h))
		if job.Status != store.StatusFailed || len(box.specs) != 0 {
			t.Errorf("%s: %+v, sandbox runs %d", name, job, len(box.specs))
		}
	}
}

const overviewInput = `{"app_name":"Level","headline":"Offline level; admin at ops@example.com","structure":{"title":"a","body":"b"},"connections":{"title":"c","body":"server 10.0.0.9"},"permissions":{"title":"e","body":"f"},"lessons":{"title":"g","body":"h"}}`

func overviewCall(id, input string) string {
	return fmt.Sprintf(`{"type":"tool_call","callId":%q,"tool":"mcp__findings__write_overview","input":%s}`, id, input)
}

func TestOverviewIsValidatedRedactedAndStored(t *testing.T) {
	box := &fakeSandbox{lines: []string{
		overviewCall("bad", `{"app_name":"x"}`), result("bad", "completed"),
		overviewCall("o", overviewInput), result("o", "completed"),
		stepEvent, finalEvent,
	}}
	h := newHarness(t, box)
	job := h.runOne(t, "j1")
	if job.Status != store.StatusCompleted || job.Redactions != 1 {
		t.Fatalf("%+v", job)
	}
	if strings.Contains(job.Overview, "ops@example.com") || !strings.Contains(job.Overview, "server 10.0.0.9") {
		t.Fatalf("overview must lose the e-mail and keep the address: %s", job.Overview)
	}
	if !strings.Contains(job.Overview, `"app_name":"Level"`) || !strings.Contains(job.Overview, `"lessons":{"title":"g","body":"h"}`) {
		t.Fatalf("overview lost content: %s", job.Overview)
	}
}

func TestProxyAndHostUploadMapping(t *testing.T) {
	box := &fakeSandbox{lines: []string{stepEvent, finalEvent}}
	h := newHarness(t, box)
	h.worker.RunnerProxy = "http://egress-proxy:3128"
	h.worker.HostUploads = "/srv/rea/uploads"
	if job := h.runOne(t, "j1"); job.Status != store.StatusCompleted {
		t.Fatalf("%+v", job)
	}
	spec := box.specs[0]
	want := []string{"DEEPSEEK_API_KEY=" + testKey, "HTTPS_PROXY=http://egress-proxy:3128", "HTTP_PROXY=http://egress-proxy:3128", "NODE_USE_ENV_PROXY=1"}
	if strings.Join(spec.Env, "|") != strings.Join(want, "|") {
		t.Fatalf("env %v", spec.Env)
	}
	if spec.SamplePath != "/srv/rea/uploads/"+filepath.Base(h.sample) {
		t.Fatalf("sample path %q", spec.SamplePath)
	}
}

func TestProfileChoosesTheRunnerCommand(t *testing.T) {
	box := &fakeSandbox{lines: []string{stepEvent, finalEvent}}
	h := newHarness(t, box)
	if job := h.runOne(t, "j1"); job.Status != store.StatusCompleted {
		t.Fatalf("%+v", job)
	}
	want := "unpack -apk -in /in/sample.apk -- dsh --profile headless --patch /etc/runner/dsh.patch.yml --patch /etc/runner/profiles/apk/tools.patch.yml --json Analyze the Android APK at /in/sample.apk."
	if got := strings.Join(box.specs[0].Command, " "); got != want {
		t.Fatalf("%q", got)
	}
	if box.specs[0].MemoryBytes != 6<<30 {
		t.Fatalf("memory %d", box.specs[0].MemoryBytes)
	}
	if box.specs[0].Scratch != "" {
		t.Fatalf("a directly uploaded program needs no scratch volume: %q", box.specs[0].Scratch)
	}
}

func TestKindWithoutAProfileFailsBeforeSpendingAnything(t *testing.T) {
	box := &fakeSandbox{lines: []string{stepEvent, finalEvent}}
	h := newHarness(t, box)
	ctx := context.Background()
	now := time.Now()
	upload := store.Upload{ID: "native", Owner: "o", SHA256: "n", Filename: "tool", Kind: "aab", Size: 3, Path: h.sample, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := h.worker.Store.CreateUpload(ctx, upload); err != nil {
		t.Fatal(err)
	}
	if err := h.worker.Store.CreateJob(ctx, store.Job{ID: "j-dmg", UploadID: "native", Owner: "o", CreatedAt: now}, nil); err != nil {
		t.Fatal(err)
	}
	job, err := h.worker.Store.ClaimNextJob(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	h.worker.process(ctx, job, h.worker.Sandbox)
	done, err := h.worker.Store.GetJob(ctx, "j-dmg")
	if err != nil || done.Status != store.StatusFailed || done.Error != "this file type cannot be analyzed yet" || done.SpentUSD != 0 {
		t.Fatalf("%+v %v", done, err)
	}
	if len(box.specs) != 0 {
		t.Fatalf("a sandbox was started for a kind without a profile: %+v", box.specs)
	}
}

func TestProfileLimitsOverrideWorkerDefaults(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	h.worker.RunLimits = dshrun.Limits{MaxSteps: 40, MaxTokens: 9, Timeout: time.Minute}
	h.worker.MemoryBytes = 4 << 30
	limits, memory := h.worker.limitsFor(profile.Profile{}, 1)
	if limits != h.worker.RunLimits || memory != 4<<30 {
		t.Fatalf("%+v %d", limits, memory)
	}
	limits, memory = h.worker.limitsFor(profile.Profile{MaxSteps: 12, Timeout: time.Hour, MemoryBytes: 6 << 30}, 1)
	if limits.MaxSteps != 12 || limits.Timeout != time.Hour || limits.MaxTokens != 9 || memory != 6<<30 {
		t.Fatalf("%+v %d", limits, memory)
	}
	tiered := profile.Profile{Tiers: []profile.Tier{
		{UpToBytes: 100, Timeout: 2 * time.Minute, MemoryBytes: 1 << 30},
		{UpToBytes: 1000, Timeout: 5 * time.Minute, MemoryBytes: 2 << 30},
	}}
	for size, want := range map[int64]time.Duration{1: 2 * time.Minute, 100: 2 * time.Minute, 101: 5 * time.Minute, 1000: 5 * time.Minute, 5000: 5 * time.Minute} {
		if limits, _ := h.worker.limitsFor(tiered, size); limits.Timeout != want {
			t.Errorf("%d bytes: timeout %s, want %s", size, limits.Timeout, want)
		}
	}
	if _, memory := h.worker.limitsFor(tiered, 500); memory != 2<<30 {
		t.Fatalf("memory for the second tier: %d", memory)
	}
}

func TestSampleSizeChoosesTheSandboxBudget(t *testing.T) {
	box := &fakeSandbox{lines: []string{stepEvent, finalEvent}}
	h := newHarness(t, box)
	ctx := context.Background()
	now := time.Now()
	upload := store.Upload{ID: "big", Owner: "o", SHA256: "b", Filename: "tool", Kind: "elf", Size: 20 << 20, Path: h.sample, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := h.worker.Store.CreateUpload(ctx, upload); err != nil {
		t.Fatal(err)
	}
	if err := h.worker.Store.CreateJob(ctx, store.Job{ID: "j-big", UploadID: "big", Owner: "o", CreatedAt: now}, nil); err != nil {
		t.Fatal(err)
	}
	job, err := h.worker.Store.ClaimNextJob(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	h.worker.process(ctx, job, h.worker.Sandbox)
	if len(box.specs) != 1 || box.specs[0].MemoryBytes != 6<<30 {
		t.Fatalf("a 20 MB native program should get the second tier's memory: %+v", box.specs)
	}
}

func TestTimeoutKeepsWhatWasFoundAndSaysWhy(t *testing.T) {
	box := &fakeSandbox{lines: []string{call("a", goodInput), result("a", "completed"), stepEvent}, block: true}
	h := newHarness(t, box)
	h.worker.RunLimits.Timeout = 150 * time.Millisecond
	job := h.runKind(t, "j1", "jar", 100)
	if job.Status != dshrun.StatusTimeout || !strings.Contains(job.Error, "exceeded") {
		t.Fatalf("%+v", job)
	}
	findings, err := h.worker.Store.Findings(context.Background(), "j1", 0)
	if err != nil || len(findings) != 1 {
		t.Fatalf("findings reported before the timeout were lost: %+v %v", findings, err)
	}
}

func (h *harness) runKind(t *testing.T, id, kind string, size int64) store.Job {
	t.Helper()
	return h.runKindOn(t, id, kind, size, h.worker.Sandbox)
}

func (h *harness) runKindOn(t *testing.T, id, kind string, size int64, analyzer Sandbox) store.Job {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	upload := store.Upload{ID: "u-" + id, Owner: "o", SHA256: "s-" + id, Filename: "bundle", Kind: kind, Size: size, Path: h.sample, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := h.worker.Store.CreateUpload(ctx, upload); err != nil {
		t.Fatal(err)
	}
	if err := h.worker.Store.CreateJob(ctx, store.Job{ID: id, UploadID: upload.ID, Owner: "o", CreatedAt: now}, nil); err != nil {
		t.Fatal(err)
	}
	job, err := h.worker.Store.ClaimNextJob(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	h.worker.process(ctx, job, analyzer)
	done, err := h.worker.Store.GetJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

const chosenELF = `{"format":"zip","file_count":3,"choice":{"primary":{"path":"bin/tool","kind":"elf","size":20971520}}}`

func TestArchiveIsInspectedWithoutTheModelThenAnalyzedAsWhatItHolds(t *testing.T) {
	box := &fakeSandbox{script: [][]string{{"unpack progress noise", chosenELF}, {call("a", goodInput), result("a", "completed"), stepEvent, finalEvent}}}
	h := newHarness(t, box)
	h.worker.Network = "rea-sandbox"
	job := h.runKind(t, "j-zip", "zip", 4<<20)
	if job.Status != store.StatusCompleted || len(box.specs) != 2 {
		t.Fatalf("%+v, %d sandbox runs", job, len(box.specs))
	}
	inspect, analyze := box.specs[0], box.specs[1]
	if strings.Join(inspect.Command, " ") != "unpack -in /in/sample -out /scratch/unpacked -max-total-bytes 2147483648 -choose" || inspect.Network != "none" || len(inspect.Env) != 0 || inspect.SampleTarget != "/in/sample" {
		t.Fatalf("the inspection stage must run offline and without the model key: %+v", inspect)
	}
	command := strings.Join(analyze.Command, " ")
	if !strings.HasPrefix(command, "unpack -in /in/sample -out /scratch/unpacked -max-total-bytes 2147483648 -choose -prepare /tmp/prepared -expect elf -- dsh ") || !strings.Contains(command, "/etc/runner/profiles/elf/tools.patch.yml") {
		t.Fatalf("%q", command)
	}
	if analyze.Network != "rea-sandbox" || analyze.WorkingDir != "/etc/runner/profiles/elf" || analyze.Env[0] != "DEEPSEEK_API_KEY="+testKey {
		t.Fatalf("%+v", analyze)
	}
	if analyze.MemoryBytes != 6<<30 {
		t.Fatalf("limits follow the program's size, not the archive's: %d", analyze.MemoryBytes)
	}
	if inspect.Scratch != "/scratch" || analyze.Scratch != "/scratch" {
		t.Fatalf("both archive stages unpack onto the scratch volume: %q %q", inspect.Scratch, analyze.Scratch)
	}
	if inspect.Name == analyze.Name {
		t.Fatal("both stages used one container name")
	}
}

func TestTheLaneSandboxRunsOnlyTheAnalysisAndInspectionStaysLocal(t *testing.T) {
	local := &fakeSandbox{lines: []string{chosenELF}}
	lane := &fakeSandbox{lines: []string{call("a", goodInput), result("a", "completed"), stepEvent, finalEvent}}
	h := newHarness(t, local)
	job := h.runKindOn(t, "j-lane", "zip", 4<<20, lane)
	if job.Status != store.StatusCompleted {
		t.Fatalf("%+v", job)
	}
	if len(local.specs) != 1 || local.specs[0].Network != "none" {
		t.Fatalf("the archive inspection must run on the local sandbox: %+v", local.specs)
	}
	if len(lane.specs) != 1 || !strings.Contains(strings.Join(lane.specs[0].Command, " "), "-expect elf") {
		t.Fatalf("the analysis must run on the lane's sandbox: %+v", lane.specs)
	}
}

func TestArchiveProblemsEndTheJobBeforeAnyModelSpend(t *testing.T) {
	cases := map[string]struct {
		output []string
		exit   int
		want   string
	}{
		"no program":            {[]string{`{"error":"nothing","code":"no_program"}`}, 1, "the archive contains no program that can be analyzed"},
		"source code":           {[]string{`{"error":"12 source files","code":"source_code"}`}, 1, "the archive holds source code, not a compiled program; this service analyzes compiled programs"},
		"too large":             {[]string{`{"error":"bomb","code":"too_large"}`}, 1, "the archive unpacks to more than the allowed size"},
		"unsafe":                {[]string{`{"error":"../x","code":"unsafe"}`}, 1, "the archive could not be unpacked safely"},
		"unreadable":            {[]string{`{"error":"apfs","code":"unsupported"}`}, 1, "the archive uses a format or compression that cannot be read yet"},
		"unknown code":          {[]string{`{"error":"x","code":"something_new"}`}, 1, "the archive could not be unpacked safely"},
		"crashed":               {[]string{"panic: boom"}, 2, "the archive could not be unpacked safely"},
		"no output":             {nil, 0, "the archive could not be unpacked safely"},
		"kind without profile":  {[]string{`{"choice":{"primary":{"kind":"aab","size":10}}}`}, 0, "the main program in the archive is a aab file, which cannot be analyzed yet"},
		"war inside not yet":    {[]string{`{"choice":{"primary":{"kind":"war","size":11}}}`}, 0, "the main program in the archive is a war file, which cannot be analyzed yet"},
		"kind the server never": {[]string{`{"choice":{"primary":{"kind":"<script>alert(1)</script>","size":10}}}`}, 0, "the archive contains no program that can be analyzed"},
	}
	for name, tc := range cases {
		box := &fakeSandbox{script: [][]string{tc.output}, exits: []sandbox.Exit{{Code: tc.exit}}, lines: []string{stepEvent, finalEvent}}
		h := newHarness(t, box)
		job := h.runKind(t, "j1", "gzip", 100)
		if job.Status != store.StatusFailed || job.Error != tc.want || job.SpentUSD != 0 || job.Steps != 0 {
			t.Errorf("%s: %+v", name, job)
		}
		if len(box.specs) != 1 {
			t.Errorf("%s: the analysis sandbox was started (%d runs)", name, len(box.specs))
		}
	}
}

func TestEncryptedMainProgramChangesOnlyTheTaskGivenToTheModel(t *testing.T) {
	for name, tc := range map[string]struct {
		line      string
		encrypted bool
	}{
		"encrypted":     {`{"package":{"format":"ipa","encrypted":true},"choice":{"primary":{"kind":"macho","size":4096}}}`, true},
		"not encrypted": {`{"package":{"format":"ipa"},"choice":{"primary":{"kind":"macho","size":4096}}}`, false},
	} {
		box := &fakeSandbox{script: [][]string{{tc.line}, {stepEvent, finalEvent}}}
		h := newHarness(t, box)
		job := h.runKind(t, "j1", "ipa", 5000)
		if job.Status != store.StatusCompleted || len(box.specs) != 2 {
			t.Fatalf("%s: %+v, %d runs", name, job, len(box.specs))
		}
		command := strings.Join(box.specs[1].Command, " ")
		if strings.Contains(command, "Its code section is encrypted") != tc.encrypted || !strings.Contains(command, "main executable of an iOS app") ||
			!strings.Contains(command, "-expect macho") || !strings.Contains(command, "/etc/runner/profiles/macho/tools.patch.yml") {
			t.Errorf("%s: %q", name, command)
		}
	}
	box := &fakeSandbox{script: [][]string{{`{"package":{"encrypted":"yes"},"choice":{"primary":{"kind":"macho","size":4096}}}`}, {stepEvent, finalEvent}}}
	h := newHarness(t, box)
	if job := h.runKind(t, "j1", "ipa", 5000); job.Status != store.StatusFailed || len(box.specs) != 1 || job.SpentUSD != 0 {
		t.Errorf("inspection output that does not parse must not start the analysis: %+v", job)
	}
	for line, wanted := range map[string]bool{
		`{"package":{"format":"app"},"choice":{"primary":{"kind":"macho","size":4096}}}`: true,
		`{"package":{"format":"app"},"choice":{"primary":{"kind":"asar","size":4096}}}`:  false,
		`{"package":{"format":"deb"},"choice":{"primary":{"kind":"macho","size":4096}}}`: false,
	} {
		desk := &fakeSandbox{script: [][]string{{line}, {stepEvent, finalEvent}}}
		h = newHarness(t, desk)
		if job := h.runKind(t, "j1", "zip", 5000); job.Status != store.StatusCompleted || strings.Contains(strings.Join(desk.specs[1].Command, " "), "macOS app bundle") != wanted {
			t.Errorf("%s: %+v", line, job)
		}
	}
	plain := &fakeSandbox{script: [][]string{{`{"choice":{"primary":{"kind":"macho","size":4096}}}`}, {stepEvent, finalEvent}}}
	h = newHarness(t, plain)
	if job := h.runKind(t, "j1", "zip", 5000); job.Status != store.StatusCompleted || strings.Contains(strings.Join(plain.specs[1].Command, " "), "iOS") {
		t.Errorf("a Mach-O from an ordinary zip is not an iOS app: %+v", job)
	}
}

func TestImplausibleProgramSizeFallsBackToTheUploadSize(t *testing.T) {
	huge := `{"choice":{"primary":{"kind":"elf","size":9000000000000}}}`
	box := &fakeSandbox{script: [][]string{{huge}, {stepEvent, finalEvent}}}
	h := newHarness(t, box)
	if job := h.runKind(t, "j1", "tar", 1000); job.Status != store.StatusCompleted {
		t.Fatalf("%+v", job)
	}
	if box.specs[1].MemoryBytes != 4<<30 {
		t.Fatalf("a claimed size the upload could not contain chose the limits: %d", box.specs[1].MemoryBytes)
	}
}

type sharedSandbox struct {
	mu      sync.Mutex
	active  int
	peak    int
	specs   []sandbox.Spec
	started chan struct{}
	release chan struct{}
}

func (s *sharedSandbox) Run(ctx context.Context, spec sandbox.Spec, handle func(io.Reader)) (sandbox.Exit, error) {
	s.mu.Lock()
	s.active++
	s.peak = max(s.peak, s.active)
	s.specs = append(s.specs, spec)
	s.mu.Unlock()
	s.started <- struct{}{}
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	job := spec.Labels["job"]
	label := fmt.Sprintf(`{"category":"identity","label":%q,"summary":"Seen only by its own job.","confidence":"observed","evidence":[{"source":%q}]}`, "from-"+job, job)
	handle(strings.NewReader(strings.Join([]string{call("c-"+job, label), result("c-"+job, "completed"), stepEvent, finalEvent}, "\n") + "\n"))
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
	return sandbox.Exit{}, nil
}

func TestTwoLanesRunTwoJobsAtOnceAndKeepThemApart(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	shared := &sharedSandbox{started: make(chan struct{}, 8), release: make(chan struct{})}
	h.worker.Sandbox = shared
	h.worker.Concurrency = 2
	for _, id := range []string{"j1", "j2", "j3"} {
		h.enqueue(t, id)
	}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- h.worker.Run(ctx) }()
	for i := 0; i < 2; i++ {
		select {
		case <-shared.started:
		case <-time.After(5 * time.Second):
			t.Fatal("the second job did not start while the first was still running")
		}
	}
	select {
	case <-shared.started:
		t.Fatal("a third job started with only two lanes")
	case <-time.After(150 * time.Millisecond):
	}
	close(shared.release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		done := 0
		for _, id := range []string{"j1", "j2", "j3"} {
			job, err := h.worker.Store.GetJob(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if job.Status == store.StatusCompleted {
				done++
			}
		}
		if done == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of 3 jobs completed", done)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if shared.peak != 2 {
		t.Fatalf("most jobs running at once: %d", shared.peak)
	}
	names := map[string]bool{}
	for _, spec := range shared.specs {
		names[spec.Name] = true
	}
	if len(names) != 3 {
		t.Fatalf("each job needs its own container: %v", names)
	}
	for _, id := range []string{"j1", "j2", "j3"} {
		findings, err := h.worker.Store.Findings(context.Background(), id, 0)
		if err != nil || len(findings) != 1 || findings[0].Label != "from-"+id {
			t.Fatalf("%s holds %+v %v", id, findings, err)
		}
	}
	h.worker.Concurrency = maxConcurrency + 1
	if err := h.worker.Run(context.Background()); err == nil {
		t.Fatal("an absurd concurrency was accepted")
	}
}

func reaCall(id, tool, input string) string {
	return fmt.Sprintf(`{"type":"tool_call","callId":%q,"tool":"mcp__rea__%s","input":%s}`, id, tool, input)
}

func TestActivityNamesToolsAndSafeSymbolsAndNeverCarriesToolArguments(t *testing.T) {
	const token = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	const planted = "AKIAIOSFODNN7EXAMPLE"
	box := &fakeSandbox{lines: []string{
		reaCall("t1", "inspect_android_class", `{"path":"/in/sample.apk","class_name":"org.example.Main"}`), result("t1", "completed"),
		reaCall("t2", "search_android_classes", `{"query":"`+token+` hunter2-internal-host.corp"}`), result("t2", "completed"),
		reaCall("t3", "inspect_android_class", `{"class_name":"`+token+`"}`), result("t3", "completed"),
		reaCall("t4", "inspect_android_class", `{"class_name":"`+planted+`"}`), result("t4", "completed"),
		reaCall("t5", "capture_process_scenario", `{"command":"`+token+`"}`), result("t5", "completed"),
		call("t6", goodInput), result("t6", "completed"),
		reaCall("t7", "inspect_android_class", `{"class_name":"org.example.Last"}`), result("t7", "completed"),
		stepEvent, finalEvent,
	}}
	h := newHarness(t, box)
	ctx := context.Background()
	var seen []store.Activity
	h.worker.Now = func() time.Time {
		if current, known, err := h.worker.Store.CurrentActivity(ctx, "j1"); err == nil && known {
			seen = append(seen, current)
		}
		return time.Now()
	}
	job := h.runOne(t, "j1")
	if job.Status != store.StatusCompleted {
		t.Fatalf("%+v", job)
	}
	want := map[store.Activity]bool{
		{Tool: "inspect_android_class", Symbol: "org.example.Main", InFlight: true, Calls: 0}:  false,
		{Tool: "inspect_android_class", Symbol: "org.example.Main", InFlight: false, Calls: 1}: false,
		{Tool: "search_android_classes", InFlight: true, Calls: 1}:                             false,
		{Tool: "inspect_android_class", InFlight: true, Calls: 2}:                              false,
		{Tool: "other", InFlight: true, Calls: 4}:                                              false,
		{Tool: "emit_finding", InFlight: true, Calls: 5}:                                       false,
	}
	for _, current := range seen {
		if _, expected := want[current]; expected {
			want[current] = true
		}
		for _, secret := range []string{token, planted, "hunter2", "capture_process_scenario", "/in/sample.apk"} {
			if strings.Contains(current.Tool+" "+current.Symbol, secret) {
				t.Errorf("%q reached the activity: %+v", secret, current)
			}
		}
	}
	for current, observed := range want {
		if !observed {
			t.Errorf("never saw %+v among %+v", current, seen)
		}
	}
	if _, known, err := h.worker.Store.CurrentActivity(ctx, "j1"); err != nil || known {
		t.Fatalf("activity must be gone once the job has ended: %v %v", known, err)
	}
	directory := filepath.Dir(h.sample)
	var written []byte
	for _, name := range []string{"app.db", "app.db-wal"} {
		data, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil {
			continue
		}
		written = append(written, data...)
	}
	if !bytes.Contains(written, []byte("WAKE_LOCK")) || !bytes.Contains(written, []byte("org.example.Main")) {
		t.Fatal("the database files were not read: the stored finding and the safe symbol should be in them")
	}
	for _, secret := range []string{token, planted, "hunter2"} {
		if bytes.Contains(written, []byte(secret)) {
			t.Errorf("%q was written to the database files", secret)
		}
	}
	for _, secret := range []string{token, planted, "hunter2"} {
		if strings.Contains(h.logs.String(), secret) {
			t.Errorf("%q reached the log: %s", secret, h.logs.String())
		}
	}
}

var (
	signerA        = strings.Repeat("a1", 32)
	signerB        = strings.Repeat("b2", 32)
	identityByA    = `{"type":"identity","identity":{"platform":"android","identifier":"org.example.app","version":"1.2","build":"12","signer":"` + signerA + `","verified":true}}`
	identityByB    = `{"type":"identity","identity":{"platform":"android","identifier":"org.example.app","version":"1.2","build":"12","signer":"` + signerB + `","verified":true}}`
	unverifiedSame = `{"type":"identity","identity":{"platform":"android","identifier":"org.example.app","unverified":"no_v2_signature"}}`
	prepareCall    = `{"type":"tool_call","callId":"prepare-identity","tool":"mcp__findings__emit_finding","input":` + goodInput + `}`
	prepareResult  = `{"type":"tool_result","callId":"prepare-identity","status":"completed"}`
	modelCall      = `{"type":"tool_call","callId":"c1","tool":"mcp__rea__inspect_android_package","input":{}}`
)

func TestIdentityFromThePrepareStepBecomesTheAppKey(t *testing.T) {
	ctx := context.Background()
	run := func(id string, lines ...string) (store.Job, appidApp, bool) {
		box := &fakeSandbox{lines: append(lines, stepEvent, finalEvent)}
		h := newHarness(t, box)
		job := h.runOne(t, id)
		app, found, err := h.worker.Store.JobApp(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return job, appidApp{Key: app.Key, Verified: app.Verified, Signer: app.Signer, Identifier: app.Identifier}, found
	}
	job, first, found := run("j1", prepareCall, prepareResult, identityByA)
	if job.Status != store.StatusCompleted || !found || !first.Verified || first.Signer != signerA || first.Identifier != "org.example.app" {
		t.Fatalf("%+v %+v %t", job, first, found)
	}
	_, again, _ := run("j2", identityByA)
	_, other, _ := run("j3", identityByB)
	_, unsigned, _ := run("j4", unverifiedSame)
	if first.Key != again.Key {
		t.Fatalf("the same package under the same verified key is one app: %q %q", first.Key, again.Key)
	}
	if other.Key == first.Key || unsigned.Key == first.Key || unsigned.Key == other.Key || unsigned.Verified {
		t.Fatalf("another key, or no verified key, is never the same app: %q %q %q", first.Key, other.Key, unsigned.Key)
	}
}

func TestIdentityIsOnlyTakenBeforeTheModelStartsAndOnlyOnce(t *testing.T) {
	ctx := context.Background()
	for name, lines := range map[string][]string{
		"after a model tool call": {modelCall, identityByA},
		"after a step":            {stepEvent, identityByA},
		"malformed":               {`{"type":"identity","identity":{"platform":"android","identifier":"../x","signer":"` + signerA + `","verified":true}}`},
		"claims without a key":    {`{"type":"identity","identity":{"platform":"android","identifier":"org.example.app","verified":true}}`},
		"missing":                 {},
	} {
		box := &fakeSandbox{lines: append(lines, stepEvent, finalEvent)}
		h := newHarness(t, box)
		if job := h.runOne(t, "j1"); job.Status != store.StatusCompleted {
			t.Fatalf("%s: a bad or late identity never fails the analysis: %+v", name, job)
		}
		if app, found, err := h.worker.Store.JobApp(ctx, "j1"); err != nil || found {
			t.Fatalf("%s: %+v %t %v", name, app, found, err)
		}
	}
	box := &fakeSandbox{lines: []string{identityByA, identityByB, stepEvent, finalEvent}}
	h := newHarness(t, box)
	h.runOne(t, "j1")
	if app, found, err := h.worker.Store.JobApp(ctx, "j1"); err != nil || !found || app.Signer != signerA {
		t.Fatalf("the first identity stands: %+v %t %v", app, found, err)
	}
}

type appidApp struct {
	Key        string
	Verified   bool
	Signer     string
	Identifier string
}

func TestPrepareStepFindingsAreNotCountedAsToolCalls(t *testing.T) {
	box := &fakeSandbox{lines: []string{
		prepareCall, prepareResult,
		`{"type":"tool_call","callId":"prepare-selection","tool":"mcp__findings__emit_finding","input":` + goodInput + `}`,
		`{"type":"tool_result","callId":"prepare-selection","status":"completed"}`,
		reaCall("t1", "inspect_android_class", `{"class_name":"org.example.Main"}`),
		stepEvent, finalEvent,
	}}
	h := newHarness(t, box)
	ctx := context.Background()
	var seen []store.Activity
	h.worker.Now = func() time.Time {
		if current, known, err := h.worker.Store.CurrentActivity(ctx, "j1"); err == nil && known {
			seen = append(seen, current)
		}
		return time.Now()
	}
	job := h.runOne(t, "j1")
	if job.Status != store.StatusCompleted {
		t.Fatalf("%+v", job)
	}
	findings, err := h.worker.Store.Findings(ctx, "j1", 0)
	if err != nil || len(findings) != 2 {
		t.Fatalf("both prepare findings are still stored: %d %v", len(findings), err)
	}
	if len(seen) == 0 {
		t.Fatal("the model's first call must show up as activity")
	}
	for _, activity := range seen {
		if activity.Tool != "inspect_android_class" || activity.Calls != 0 || !activity.InFlight {
			t.Fatalf("the first analysis call is in flight with no calls finished before it, whatever the prepare step reported: %+v", activity)
		}
	}
}

func TestOwnKeyLaneRunsBesidePlatformLane(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	shared := &sharedSandbox{started: make(chan struct{}, 8), release: make(chan struct{})}
	h.worker.Sandbox = shared
	h.worker.Concurrency = 1
	h.worker.UserLanes = 1
	h.enqueue(t, "p1")
	h.enqueue(t, "p2")
	sealed, err := h.worker.Sealer.Seal(ownKey, "own")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.worker.Store.CreateJob(context.Background(), store.Job{ID: "own", UploadID: "u", Owner: "o", CreatedAt: time.Now()}, sealed); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- h.worker.Run(ctx) }()
	for range 2 {
		select {
		case <-shared.started:
		case <-time.After(5 * time.Second):
			t.Fatal("the two lanes did not both start a job")
		}
	}
	select {
	case <-shared.started:
		t.Fatal("a third job started with one platform lane and one own-key lane")
	case <-time.After(150 * time.Millisecond):
	}
	shared.mu.Lock()
	first := map[string]string{}
	for _, spec := range shared.specs {
		first[spec.Labels["job"]] = spec.Env[0]
	}
	shared.mu.Unlock()
	if len(first) != 2 || first["p1"] == "" || first["own"] != "DEEPSEEK_API_KEY="+ownKey {
		t.Fatalf("lanes started %v", first)
	}
	close(shared.release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		job, err := h.worker.Store.GetJob(context.Background(), "p2")
		if err != nil {
			t.Fatal(err)
		}
		if job.Status == store.StatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("p2 ended as %s", job.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	h.worker.UserLanes = -1
	if err := h.worker.Run(context.Background()); err == nil {
		t.Fatal("a negative own-key lane count was accepted")
	}
}

func TestRemoteLanesRunOnlyPlatformJobsOnTheRemoteSandbox(t *testing.T) {
	local := &fakeSandbox{lines: []string{stepEvent, finalEvent}}
	remote := &fakeSandbox{lines: []string{stepEvent, finalEvent}}
	h := newHarness(t, local)
	h.worker.Concurrency = 0
	h.worker.Remote = remote
	h.worker.RemoteLanes = 1
	h.enqueue(t, "plat")
	sealed, err := h.worker.Sealer.Seal(ownKey, "own")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.worker.Store.CreateJob(context.Background(), store.Job{ID: "own", UploadID: "u", Owner: "o", CreatedAt: time.Now()}, sealed); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- h.worker.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		job, err := h.worker.Store.GetJob(context.Background(), "plat")
		if err != nil {
			t.Fatal(err)
		}
		if job.Status == store.StatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the platform job ended as %s", job.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if len(remote.specs) != 1 || len(local.specs) != 0 {
		t.Fatalf("with no local platform lane the job must run remotely: %d remote, %d local", len(remote.specs), len(local.specs))
	}
	own, err := h.worker.Store.GetJob(context.Background(), "own")
	if err != nil {
		t.Fatal(err)
	}
	if own.Status != store.StatusQueued {
		t.Fatalf("a job run with the owner's key must never go to the remote lane: %s", own.Status)
	}
}

type roomySandbox struct {
	fakeSandbox
	room bool
}

func (r *roomySandbox) HasRoom() bool { return r.room }

func TestLocalPlatformLanesLeaveJobsToAnIdleExecutor(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	remote := &roomySandbox{room: true}
	h.worker.Remote, h.worker.RemoteLanes = remote, 1
	if !h.worker.yieldsToRemote(store.LanePlatform) {
		t.Fatal("a local platform lane must leave the job to an executor with a free lane")
	}
	if h.worker.yieldsToRemote(store.LaneUser) || h.worker.yieldsToRemote(store.LaneRemote) {
		t.Fatal("only the local platform lane yields")
	}
	remote.room = false
	if h.worker.yieldsToRemote(store.LanePlatform) {
		t.Fatal("a busy or absent executor must not hold jobs back")
	}
}

func TestLaneCountsAreChecked(t *testing.T) {
	cases := map[string]func(*Worker){
		"no platform lane at all":               func(w *Worker) { w.Concurrency = 0 },
		"remote lanes without a remote sandbox": func(w *Worker) { w.RemoteLanes = 1 },
		"negative remote lanes":                 func(w *Worker) { w.Remote = &fakeSandbox{}; w.RemoteLanes = -1 },
		"too many remote lanes":                 func(w *Worker) { w.Remote = &fakeSandbox{}; w.RemoteLanes = maxConcurrency + 1 },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, &fakeSandbox{})
			change(h.worker)
			if err := h.worker.Run(context.Background()); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestOutOfMemoryIsNamedButOtherLimitsWin(t *testing.T) {
	oom := sandbox.Exit{Code: 137, OutOfMemory: true, Diagnostics: "java.lang.OutOfMemoryError at /in/secret"}
	h := newHarness(t, &fakeSandbox{lines: []string{stepEvent}, exit: oom})
	job := h.runOne(t, "j1")
	if job.Status != store.StatusFailed || job.Error != outOfMemory {
		t.Fatalf("%+v", job)
	}
	if !strings.Contains(h.logs.String(), "ran out of memory") {
		t.Fatalf("the worker log must say so: %s", h.logs.String())
	}
	h = newHarness(t, &fakeSandbox{lines: []string{stepEvent}, exit: sandbox.Exit{Code: 137}})
	if job := h.runOne(t, "j2"); job.Error == outOfMemory {
		t.Fatalf("exit 137 alone is a kill, not memory: %+v", job)
	}
	h = newHarness(t, &fakeSandbox{lines: []string{stepEvent, `{"type":"final","text":"done"}`}, exit: sandbox.Exit{OutOfMemory: true}})
	if job := h.runOne(t, "j3"); job.Status != store.StatusCompleted {
		t.Fatalf("a run that finished keeps its result even if a child process was killed for memory: %+v", job)
	}
}

func TestArchiveInspectionOutOfMemoryIsNamed(t *testing.T) {
	for name, output := range map[string][]string{
		"silent":   {"fatal error: runtime: out of memory"},
		"answered": {`{"error":"bomb","code":"too_large"}`},
	} {
		box := &fakeSandbox{script: [][]string{output}, exits: []sandbox.Exit{{Code: 137, OutOfMemory: true}}, lines: []string{stepEvent, finalEvent}}
		h := newHarness(t, box)
		job := h.runKind(t, "j1", "gzip", 100)
		if job.Status != store.StatusFailed || job.Error != outOfMemory || job.SpentUSD != 0 || len(box.specs) != 1 {
			t.Errorf("%s: %+v, %d runs", name, job, len(box.specs))
		}
	}
}

func turnError(code string) string {
	return `{"type":"status","phase":"turn_end","turn":1,"reason":{"kind":"error","error":{"message":"403: secret request id","code":"` + code + `"}}}`
}

func TestModelFailuresAreNamedByTheirCode(t *testing.T) {
	cases := map[string]string{
		"AUTH": modelKeyRejected, "INVALID_CREDENTIAL": modelKeyRejected,
		"QUOTA": modelKeyNoCredit, "ACCOUNT_QUOTA": modelKeyNoCredit,
		"TRANSPORT": modelUnreachable, "SERVER": modelUnreachable, "RATE_LIMIT": modelUnreachable, "TIMEOUT": modelUnreachable,
		"CONTEXT_WINDOW_EXCEEDED": "the analysis sandbox failed", "<script>": "the analysis sandbox failed",
	}
	for code, want := range cases {
		box := &fakeSandbox{lines: []string{stepEvent, turnError(code), `{"type":"final","text":""}`}, exit: sandbox.Exit{Code: 1, Diagnostics: "dsh: " + code + ": 403"}}
		h := newHarness(t, box)
		job := h.runOne(t, "j1")
		if job.Status != store.StatusFailed || job.Error != want {
			t.Errorf("%s: %+v", code, job)
		}
		if strings.Contains(job.Error, "secret") {
			t.Errorf("%s: provider text reached the job: %q", code, job.Error)
		}
	}
}

func TestPlatformKeyRejectionIsLoggedLoudly(t *testing.T) {
	box := &fakeSandbox{lines: []string{stepEvent, turnError("AUTH")}, exit: sandbox.Exit{Code: 1}}
	h := newHarness(t, box)
	h.runOne(t, "j1")
	if !strings.Contains(h.logs.String(), "ALERT job j1: the platform model key is not usable") {
		t.Fatalf("log: %s", h.logs.String())
	}
	box = &fakeSandbox{lines: []string{stepEvent, turnError("TRANSPORT")}, exit: sandbox.Exit{Code: 1}}
	h = newHarness(t, box)
	h.runOne(t, "j2")
	if strings.Contains(h.logs.String(), "ALERT") {
		t.Fatalf("an unreachable service is not a key problem: %s", h.logs.String())
	}
}

func TestLimitsStillWinOverAModelError(t *testing.T) {
	lines := []string{}
	for range 50 {
		lines = append(lines, stepEvent)
	}
	box := &fakeSandbox{lines: append(lines, turnError("TRANSPORT")), exit: sandbox.Exit{Code: 1}}
	h := newHarness(t, box)
	job := h.runOne(t, "j1")
	if job.Status == store.StatusFailed {
		t.Fatalf("a run that reached its step limit keeps that status: %+v", job)
	}
}

func TestTimeScaleStretchesEveryWallClockLimitForSlowerRuntimes(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	h.worker.RunLimits = dshrun.Limits{MaxSteps: 40, Timeout: 10 * time.Minute}
	h.worker.TimeScale = 2
	if limits, _ := h.worker.limitsFor(profile.Profile{}, 1); limits.Timeout != 20*time.Minute || limits.MaxSteps != 40 {
		t.Fatalf("the worker default doubles, nothing else changes: %+v", limits)
	}
	tiered := profile.Profile{Tiers: []profile.Tier{{UpToBytes: 100, Timeout: 25 * time.Minute, MemoryBytes: 1 << 30}}}
	if limits, memory := h.worker.limitsFor(tiered, 1); limits.Timeout != 50*time.Minute || memory != 1<<30 {
		t.Fatalf("a profile tier doubles too, memory stays: %+v %d", limits, memory)
	}
}

func waitForStatus(t *testing.T, h *harness, id string, want ...string) store.Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		job, err := h.worker.Store.GetJob(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(want, job.Status) {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s stayed %s", id, job.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runLanes(t *testing.T, h *harness) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- h.worker.Run(ctx) }()
	return func() {
		cancel()
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	}
}

type notStartedFirst struct {
	fakeSandbox
	refusals int
	runs     int
}

func (n *notStartedFirst) Run(ctx context.Context, spec sandbox.Spec, handle func(io.Reader)) (sandbox.Exit, error) {
	n.runs++
	if n.runs <= n.refusals {
		handle(strings.NewReader(""))
		return sandbox.Exit{Code: -1}, fmt.Errorf("%w: the sample could not be fetched", sandbox.ErrNotStarted)
	}
	return n.fakeSandbox.Run(ctx, spec, handle)
}

func TestARemoteRunThatNeverStartedIsTakenAgain(t *testing.T) {
	remote := &notStartedFirst{refusals: 1, fakeSandbox: fakeSandbox{lines: []string{stepEvent, finalEvent}}}
	h := newHarness(t, &fakeSandbox{})
	h.worker.Concurrency = 0
	h.worker.Remote, h.worker.RemoteLanes = remote, 1
	h.enqueue(t, "plat")
	stop := runLanes(t, h)
	job := waitForStatus(t, h, "plat", store.StatusCompleted, store.StatusFailed)
	time.Sleep(100 * time.Millisecond)
	stop()
	if job.Status != store.StatusCompleted || remote.runs != 2 {
		t.Fatalf("the job must go back to the queue and run on the next try: %+v, %d runs", job, remote.runs)
	}
	if !strings.Contains(h.logs.String(), "goes back to the queue") {
		t.Fatalf("the worker log must say so: %s", h.logs.String())
	}
}

func TestARunThatNeverStartsFailsAfterAFewReturns(t *testing.T) {
	remote := &notStartedFirst{refusals: 100}
	h := newHarness(t, &fakeSandbox{})
	h.worker.Concurrency = 0
	h.worker.Remote, h.worker.RemoteLanes = remote, 1
	h.enqueue(t, "plat")
	stop := runLanes(t, h)
	job := waitForStatus(t, h, "plat", store.StatusFailed)
	time.Sleep(100 * time.Millisecond)
	stop()
	if remote.runs != maxReturns+1 || job.Error != "the analysis sandbox failed" {
		t.Fatalf("%d runs, %+v", remote.runs, job)
	}
}

func TestARemoteRunThatStartedIsNotRunTwice(t *testing.T) {
	local := &fakeSandbox{lines: []string{stepEvent, finalEvent}}
	remote := &roomySandbox{room: true, fakeSandbox: fakeSandbox{lines: []string{stepEvent}, err: errors.New("the remote executor stopped answering")}}
	h := newHarness(t, local)
	h.worker.Remote, h.worker.RemoteLanes = remote, 1
	h.enqueue(t, "plat")
	stop := runLanes(t, h)
	job := waitForStatus(t, h, "plat", store.StatusCompleted, store.StatusFailed)
	time.Sleep(100 * time.Millisecond)
	stop()
	if job.Status != store.StatusFailed || len(local.specs) != 0 {
		t.Fatalf("a run that may have spent money must not be repeated: %+v, %d local", job, len(local.specs))
	}
}

type stagedSandbox struct {
	fakeSandbox
	staging time.Duration
	runs    int
	left    time.Duration
}

func (s *stagedSandbox) Staging(int64) time.Duration { return s.staging }

func (s *stagedSandbox) Run(ctx context.Context, spec sandbox.Spec, handle func(io.Reader)) (sandbox.Exit, error) {
	s.runs++
	if deadline, ok := ctx.Deadline(); ok {
		s.left = time.Until(deadline)
	}
	return s.fakeSandbox.Run(ctx, spec, handle)
}

func remoteHarness(t *testing.T, remote *stagedSandbox) *harness {
	t.Helper()
	h := newHarness(t, &fakeSandbox{})
	h.worker.Concurrency = 0
	h.worker.Remote, h.worker.RemoteLanes = remote, 1
	h.enqueue(t, "far")
	return h
}

func TestARemoteRunGetsItsTransferOnTopOfTheAnalysisTime(t *testing.T) {
	remote := &stagedSandbox{staging: 40 * time.Minute, fakeSandbox: fakeSandbox{lines: []string{stepEvent, finalEvent}}}
	h := remoteHarness(t, remote)
	stop := runLanes(t, h)
	job := waitForStatus(t, h, "far", store.StatusCompleted, store.StatusFailed)
	stop()
	if job.Status != store.StatusCompleted || len(remote.specs) != 1 {
		t.Fatalf("%+v", job)
	}
	analysis := remote.specs[0].Remote.Analysis
	if analysis <= 0 || remote.left < analysis+remote.staging {
		t.Fatalf("the worker must wait for the transfer and the whole analysis: deadline in %s, analysis %s, staging %s", remote.left, analysis, remote.staging)
	}
}

func TestARemoteTimeoutIsReportedAsATimeoutNotAsASandboxFailure(t *testing.T) {
	remote := &stagedSandbox{staging: time.Minute, fakeSandbox: fakeSandbox{lines: []string{stepEvent}, exit: sandbox.Exit{Code: 137, TimedOut: true}}}
	h := remoteHarness(t, remote)
	stop := runLanes(t, h)
	job := waitForStatus(t, h, "far", "timeout", store.StatusFailed, store.StatusCompleted)
	stop()
	if job.Status != "timeout" || !strings.HasPrefix(job.Error, "exceeded ") {
		t.Fatalf("the executor said the analysis ran out of time: %+v", job)
	}
}

func TestASampleThatArrivesTooLateFailsWithItsOwnReasonAndIsNotRequeued(t *testing.T) {
	remote := &stagedSandbox{staging: time.Minute, fakeSandbox: fakeSandbox{exit: sandbox.Exit{Code: -1, TimedOut: true}, err: fmt.Errorf("%w: the sample transfer did not finish in time", sandbox.ErrSampleTransfer)}}
	h := remoteHarness(t, remote)
	stop := runLanes(t, h)
	job := waitForStatus(t, h, "far", store.StatusFailed, store.StatusCompleted)
	time.Sleep(100 * time.Millisecond)
	stop()
	if job.Status != store.StatusFailed || job.Error != sampleTooSlow || remote.runs != 1 {
		t.Fatalf("%+v after %d runs", job, remote.runs)
	}
}
