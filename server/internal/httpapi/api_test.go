package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rea-anything/server/internal/filekind"
	"rea-anything/server/internal/queue"
	"rea-anything/server/internal/store"
	"rea-anything/server/internal/upload"
)

type fixture struct {
	api     *API
	server  *httptest.Server
	dir     string
	headers map[string]string
	logs    *strings.Builder
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(root, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "uploads")
	logs := &strings.Builder{}
	api := &API{
		Limiter: &queue.Limiter{Store: db, Limits: queue.Limits{MaxQueued: 50, OwnerActive: 50, OwnerDaily: 50, IPHourly: 500, IPPlatformDaily: 500}, Now: time.Now},
		Store:   db,
		Uploads: &upload.Service{Store: db, Dir: dir, MaxBytes: 64 << 10, Accept: filekind.NewSet(filekind.APK), TTL: time.Hour, Now: time.Now},
		Log:     log.New(logs, "", 0),
		Now:     strictlyIncreasingClock(),
		Events:  EventSettings{Poll: 10 * time.Millisecond, Heartbeat: 50 * time.Millisecond, MaxStream: 10 * time.Second},
	}
	mux := http.NewServeMux()
	api.Routes(mux)
	server := httptest.NewServer(http.NewCrossOriginProtection().Handler(mux))
	t.Cleanup(func() {
		server.Close()
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return &fixture{api: api, server: server, dir: dir, logs: logs}
}

func strictlyIncreasingClock() func() time.Time {
	var mu sync.Mutex
	var last time.Time
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if !now.After(last.Add(time.Millisecond)) {
			now = last.Add(2 * time.Millisecond)
		}
		last = now
		return now
	}
}

func apk(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, name := range []string{"AndroidManifest.xml", "classes.dex"} {
		if _, err := writer.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

type reply struct {
	StatusCode int
	RetryAfter string
	cookies    []*http.Cookie
}

func (r reply) Cookies() []*http.Cookie { return r.cookies }

func (f *fixture) do(t *testing.T, method, path, token, contentType string, body io.Reader) (reply, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, f.server.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range f.headers {
		req.Header.Set(name, value)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(resp.Body)
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	return reply{StatusCode: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After"), cookies: resp.Cookies()}, data
}

func (f *fixture) post(t *testing.T, token, field, filename string, content []byte) (reply, []byte) {
	t.Helper()
	return f.postTo(t, "/api/uploads", token, field, filename, content)
}

func (f *fixture) postTo(t *testing.T, path, token, field, filename string, content []byte) (reply, []byte) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("note", "ignored"); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	return f.do(t, http.MethodPost, path, token, form.FormDataContentType(), &body)
}

func (f *fixture) upload(t *testing.T, token string) createdView {
	t.Helper()
	resp, data := f.postTo(t, "/api/uploads?rerun=1", token, "file", "app.apk", apk(t))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	var created createdView
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatal(err)
	}
	return created
}

func (f *fixture) stored(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(f.dir)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestUploadIssuesOwnerAndQueuesJob(t *testing.T) {
	f := newFixture(t)
	resp, data := f.post(t, "", "file", "app.apk", apk(t))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
	var created createdView
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatal(err)
	}
	if !validToken(created.OwnerToken) || created.JobID == "" || created.Upload.Kind != "apk" || len(created.Upload.SHA256) != 64 {
		t.Fatalf("%+v", created)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || cookies[0].Value != created.OwnerToken || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookies %+v", cookies)
	}
	if strings.Contains(string(data), f.dir) {
		t.Fatalf("response leaks storage path: %s", data)
	}

	resp, data = f.do(t, http.MethodGet, "/api/jobs/"+created.JobID, created.OwnerToken, "", nil)
	var job jobView
	if err := json.Unmarshal(data, &job); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s %v", resp.StatusCode, data, err)
	}
	if job.Status != store.StatusQueued || job.QueuePosition != 1 || job.Findings == nil {
		t.Fatalf("%+v", job)
	}
}

func TestOwnerCookieIsSecureOnlyWhenTheSiteSaysItIsServedOverHTTPS(t *testing.T) {
	for _, secure := range []bool{false, true} {
		f := newFixture(t)
		f.api.SecureCookies = secure
		resp, data := f.post(t, "", "file", "app.apk", apk(t))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("%d %s", resp.StatusCode, data)
		}
		cookies := resp.Cookies()
		if len(cookies) != 1 || cookies[0].Secure != secure {
			t.Fatalf("secure-cookies=%v cookies %+v", secure, cookies)
		}
	}
}

func TestSecondUploadReusesOwnerAndQueuesBehind(t *testing.T) {
	f := newFixture(t)
	first := f.upload(t, "")
	second := f.upload(t, first.OwnerToken)
	if second.OwnerToken != "" {
		t.Fatalf("token reissued: %+v", second)
	}
	_, data := f.do(t, http.MethodGet, "/api/jobs/"+second.JobID, first.OwnerToken, "", nil)
	var job jobView
	if err := json.Unmarshal(data, &job); err != nil || job.QueuePosition != 2 {
		t.Fatalf("%s %v", data, err)
	}
}

func TestUnfinishedJobIsHiddenFromOthers(t *testing.T) {
	f := newFixture(t)
	created := f.upload(t, "")
	stranger := strings.Repeat("ab", ownerTokenBytes)
	for name, token := range map[string]string{"anonymous": "", "stranger": stranger, "malformed": "not-a-token"} {
		resp, _ := f.do(t, http.MethodGet, "/api/jobs/"+created.JobID, token, "", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d", name, resp.StatusCode)
		}
	}
	resp, _ := f.do(t, http.MethodGet, "/api/jobs/unknown", created.OwnerToken, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown job: %d", resp.StatusCode)
	}
}

func TestRejectedUploads(t *testing.T) {
	f := newFixture(t)
	cases := map[string]struct {
		field   string
		content []byte
		status  int
	}{
		"not an apk":  {"file", []byte("plain text"), http.StatusUnsupportedMediaType},
		"empty":       {"file", nil, http.StatusBadRequest},
		"wrong field": {"document", apk(t), http.StatusBadRequest},
		"too large":   {"file", bytes.Repeat([]byte("a"), 3<<20), http.StatusRequestEntityTooLarge},
		"just over":   {"file", bytes.Repeat([]byte("a"), (64<<10)+1), http.StatusRequestEntityTooLarge},
	}
	for name, tc := range cases {
		resp, data := f.post(t, "", tc.field, "x.apk", tc.content)
		if resp.StatusCode != tc.status {
			t.Errorf("%s: status %d %s", name, resp.StatusCode, data)
		}
	}
	resp, _ := f.do(t, http.MethodPost, "/api/uploads", "", "application/json", strings.NewReader(`{}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("non-multipart: %d", resp.StatusCode)
	}
	if n := f.stored(t); n != 0 {
		t.Errorf("%d files left after rejected uploads", n)
	}
}

const userKey = "sk-user-supplied-key-0123456789"

func TestPlatformKeyUploadsAreRateLimited(t *testing.T) {
	f := newFixture(t)
	f.api.Limiter.Limits = queue.Limits{MaxQueued: 50, OwnerActive: 1, OwnerDaily: 50, IPHourly: 500, IPPlatformDaily: 500}
	first := f.upload(t, "")
	resp, data := f.post(t, first.OwnerToken, "file", "app.apk", apk(t))
	if resp.StatusCode != http.StatusTooManyRequests || resp.RetryAfter == "" {
		t.Fatalf("%d %q %s", resp.StatusCode, resp.RetryAfter, data)
	}
	if n := f.stored(t); n != 1 {
		t.Fatalf("limited upload was stored: %d files", n)
	}
	f.headers = map[string]string{modelKeyHeader: userKey}
	if resp, data := f.post(t, first.OwnerToken, "file", "app.apk", apk(t)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("request header bypassed local limits: %d %s", resp.StatusCode, data)
	}
}

func TestFreshOwnerTokensShareTheAddressDailyQuota(t *testing.T) {
	f := newFixture(t)
	f.api.Limiter.Limits = queue.Limits{MaxQueued: 50, OwnerActive: 50, OwnerDaily: 50, IPHourly: 500, IPPlatformDaily: 2}
	f.upload(t, "")
	f.upload(t, "")
	resp, data := f.post(t, "", "file", "app.apk", apk(t))
	if resp.StatusCode != http.StatusTooManyRequests || resp.RetryAfter == "" {
		t.Fatalf("third free analysis from one address with a fresh owner: %d %q %s", resp.StatusCode, resp.RetryAfter, data)
	}
	if strings.Contains(string(data), "network") || strings.Contains(string(data), "already") {
		t.Fatalf("reason would be shown as a different limit in the web app: %s", data)
	}
	f.headers = map[string]string{modelKeyHeader: userKey}
	if resp, data := f.post(t, "", "file", "app.apk", apk(t)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("request header bypassed local limits by the free quota: %d %s", resp.StatusCode, data)
	}
}

func TestAddressLimitAndFullQueue(t *testing.T) {
	f := newFixture(t)
	f.api.Limiter.Limits = queue.Limits{MaxQueued: 50, OwnerActive: 50, OwnerDaily: 50, IPHourly: 2, IPPlatformDaily: 500}
	f.upload(t, "")
	f.upload(t, "")
	if resp, _ := f.post(t, "", "file", "app.apk", apk(t)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third upload from one address: %d", resp.StatusCode)
	}
	f.api.TrustedIPHeader = "CF-Connecting-IP"
	f.api.TrustedProxies = proxies(t, "127.0.0.1")
	f.headers = map[string]string{"CF-Connecting-IP": "203.0.113.77"}
	if resp, data := f.post(t, "", "file", "app.apk", apk(t)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("other address blocked: %d %s", resp.StatusCode, data)
	}
	f.headers = map[string]string{"CF-Connecting-IP": "not-an-address"}
	if resp, _ := f.post(t, "", "file", "app.apk", apk(t)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("malformed forwarded address bypassed the limit: %d", resp.StatusCode)
	}

	full := newFixture(t)
	full.api.Limiter.Limits = queue.Limits{MaxQueued: 1, OwnerActive: 50, OwnerDaily: 50, IPHourly: 500, IPPlatformDaily: 500}
	full.upload(t, "")
	if resp, _ := full.post(t, "", "file", "app.apk", apk(t)); resp.StatusCode != http.StatusServiceUnavailable || resp.RetryAfter == "" {
		t.Fatalf("full queue: %d", resp.StatusCode)
	}
}

func (f *fixture) finish(t *testing.T, jobID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.api.Store.ClaimNextJob(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.api.Store.SetOverview(ctx, jobID, `{"app_name":"Level","headline":"Offline level."}`); err != nil {
		t.Fatal(err)
	}
	if err := f.api.Store.FinishJob(ctx, jobID, store.Result{Status: store.StatusCompleted, Report: "r"}, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) postJSON(t *testing.T, path, token, body string) (reply, []byte) {
	t.Helper()
	return f.do(t, http.MethodPost, path, token, "application/json", strings.NewReader(body))
}

func TestQueueDepth(t *testing.T) {
	f := newFixture(t)
	f.upload(t, "")
	f.upload(t, "")
	resp, data := f.do(t, http.MethodGet, "/api/queue", "", "", nil)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(data)) != `{"queued":2,"running":0,"wait_seconds":270,"own_key_wait_seconds":270,"accepted":["apk"],"max_upload_bytes":65536,"links":false}` {
		t.Fatalf("%d %s", resp.StatusCode, data)
	}
}

func installerWith(overlay string) []byte {
	data := make([]byte, 512)
	copy(data, "MZ")
	data[0x3c] = 128
	copy(data[128:], "PE\x00\x00")
	data[128+6] = 1
	section := data[128+24:]
	copy(section, ".text")
	binary.LittleEndian.PutUint32(section[16:], 64)
	binary.LittleEndian.PutUint32(section[20:], 512)
	return append(append(data, make([]byte, 64)...), overlay...)
}

func TestUnsupportedUploadNamesWhatWasSeenAndWhatIsAccepted(t *testing.T) {
	f := newFixture(t)
	exe := make([]byte, 256)
	copy(exe, "MZ")
	exe[0x3c] = 128
	copy(exe[128:], "PE\x00\x00")
	cases := map[string]struct {
		data []byte
		kind string
	}{
		"windows program": {exe, "pe"},
		"7z archive":      {append([]byte("7z\xbc\xaf\x27\x1c"), make([]byte, 64)...), "7z"},
		"disk image":      {append(make([]byte, 1024), append([]byte("koly"), make([]byte, 508)...)...), "dmg"},
		"msi installer":   {append([]byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"), make([]byte, 504)...), "msi"},
		"nsis installer":  {installerWith("\x00\x00\x00\x00\xef\xbe\xad\xdeNullsoftInst" + strings.Repeat("d", 32)), "nsis"},
		"inno installer":  {installerWith("zlb\x1a" + strings.Repeat("d", 32)), "inno"},
		"plain text":      {[]byte("plain text"), ""},
	}
	for name, tc := range cases {
		resp, data := f.post(t, "", "file", "setup.apk", tc.data)
		var body errorView
		if err := json.Unmarshal(data, &body); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusUnsupportedMediaType || body.Kind != tc.kind || len(body.Supported) != 1 || body.Supported[0] != "apk" || !strings.Contains(body.Error, "apk") {
			t.Errorf("%s: %d %+v", name, resp.StatusCode, body)
		}
	}
	if n := f.stored(t); n != 0 {
		t.Fatalf("rejected uploads were kept: %d", n)
	}
	levels := f.formats(t)
	if len(levels) != len(filekind.All()) || levels["apk"] != "full" {
		t.Fatalf("%v", levels)
	}
	for name, tc := range cases {
		if tc.kind != "" && levels[tc.kind] != "unsupported" {
			t.Errorf("%s: the upload was declined but the format table says %q", name, levels[tc.kind])
		}
	}
}

func (f *fixture) formats(t *testing.T) map[string]string {
	t.Helper()
	resp, data := f.do(t, http.MethodGet, "/api/formats", "", "", nil)
	var body struct {
		Formats []struct {
			Kind    string `json:"kind"`
			Support string `json:"support"`
		} `json:"formats"`
		MaxUploadBytes   int64 `json:"max_upload_bytes"`
		UploadTTLSeconds int64 `json:"upload_ttl_seconds"`
	}
	if err := json.Unmarshal(data, &body); err != nil || resp.StatusCode != http.StatusOK || body.MaxUploadBytes <= 0 || body.UploadTTLSeconds != 3600 {
		t.Fatalf("%d %s %v", resp.StatusCode, data, err)
	}
	levels := map[string]string{}
	for _, format := range body.Formats {
		if _, twice := levels[format.Kind]; twice {
			t.Fatalf("%s is listed twice", format.Kind)
		}
		levels[format.Kind] = format.Support
	}
	return levels
}

func TestUploadIsRefusedWhenTheDiskIsNearlyFull(t *testing.T) {
	f := newFixture(t)
	f.api.Uploads.MinFreeBytes = 1 << 30
	f.api.Uploads.FreeBytes = func(string) (int64, error) { return 1 << 20, nil }
	resp, data := f.post(t, "", "file", "app.apk", apk(t))
	var body errorView
	if err := json.Unmarshal(data, &body); err != nil || resp.StatusCode != http.StatusInsufficientStorage || !strings.Contains(body.Error, "storage is nearly full") || resp.RetryAfter == "" {
		t.Fatalf("%d %s %v", resp.StatusCode, data, err)
	}
	if strings.Contains(string(data), "bytes") || f.stored(t) != 0 {
		t.Fatalf("the reply must not describe the disk, and nothing may be stored: %s", data)
	}
	f.api.Uploads.FreeBytes = func(string) (int64, error) { return 1 << 40, nil }
	if resp, data := f.post(t, "", "file", "app.apk", apk(t)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("with room again: %d %s", resp.StatusCode, data)
	}
}

func TestInstallersAreNotAnalyzedAsTheProgramsTheyWrap(t *testing.T) {
	f := newFixture(t)
	f.api.Uploads.Accept = filekind.NewSet(filekind.PE)
	for kind, overlay := range map[string]string{"nsis": "\x00\x00\x00\x00\xef\xbe\xad\xdeNullsoftInst", "inno": "zlb\x1a"} {
		resp, data := f.post(t, "", "file", "setup.exe", installerWith(overlay+strings.Repeat("d", 32)))
		var body errorView
		if err := json.Unmarshal(data, &body); err != nil || resp.StatusCode != http.StatusUnsupportedMediaType || body.Kind != kind {
			t.Errorf("%s: %d %+v %v", kind, resp.StatusCode, body, err)
		}
	}
	if resp, data := f.post(t, "", "file", "tool.exe", installerWith("")); resp.StatusCode != http.StatusCreated {
		t.Fatalf("an ordinary program is still accepted: %d %s", resp.StatusCode, data)
	}
	if levels := f.formats(t); levels["pe"] != "full" || levels["nsis"] != "unsupported" || levels["inno"] != "unsupported" || levels["apk"] != "unsupported" {
		t.Fatalf("the format table must follow what uploads actually get: %v", levels)
	}
}
