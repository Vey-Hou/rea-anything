package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"rea-anything/server/internal/endpoint"
	"rea-anything/server/internal/estimate"
	"rea-anything/server/internal/queue"
	"rea-anything/server/internal/store"
	"rea-anything/server/internal/upload"
)

const (
	fileField         = "file"
	multipartOverhead = 1 << 20
	modelKeyHeader    = "X-Model-Key"
)

type API struct {
	Store   *store.Store
	Uploads *upload.Service
	Log     *log.Logger
	Now     func() time.Time
	Events  EventSettings
	Limiter *queue.Limiter

	TrustedIPHeader string
	TrustedProxies  []netip.Prefix
	WorkerLanes     estimate.Lanes
	SecureCookies   bool
	BodyPace        BodyPace

	ranges rangeCache
}

type uploadView struct {
	SHA256    string    `json:"sha256"`
	Filename  string    `json:"filename"`
	Kind      string    `json:"kind"`
	Size      int64     `json:"size"`
	ExpiresAt time.Time `json:"expires_at"`
}

type createdView struct {
	JobID      string     `json:"job_id"`
	KeySource  string     `json:"key_source"`
	Upload     uploadView `json:"upload"`
	OwnerToken string     `json:"owner_token,omitempty"`
	Reused     bool       `json:"reused,omitempty"`
}

type jobUploadView struct {
	SHA256    string     `json:"sha256"`
	Filename  string     `json:"filename,omitempty"`
	Kind      string     `json:"kind"`
	Size      int64      `json:"size"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type jobView struct {
	ID            string              `json:"id"`
	Mine          bool                `json:"mine"`
	TakenDown     bool                `json:"taken_down"`
	KeySource     string              `json:"key_source,omitempty"`
	Upload        jobUploadView       `json:"upload"`
	Status        string              `json:"status"`
	QueuePosition int                 `json:"queue_position"`
	WaitSeconds   int                 `json:"wait_seconds"`
	OwnKeyWait    *int                `json:"own_key_wait_seconds,omitempty"`
	Expected      estimate.Range      `json:"expected"`
	Ahead         []estimate.Ahead    `json:"ahead"`
	Error         string              `json:"error,omitempty"`
	Report        string              `json:"report,omitempty"`
	Steps         int                 `json:"steps"`
	SpentUSD      float64             `json:"spent_usd"`
	CreatedAt     time.Time           `json:"created_at"`
	StartedAt     *time.Time          `json:"started_at,omitempty"`
	FinishedAt    *time.Time          `json:"finished_at,omitempty"`
	Redactions    int                 `json:"redactions"`
	Overview      json.RawMessage     `json:"overview,omitempty"`
	Findings      []store.Finding     `json:"findings"`
	Endpoints     []endpoint.Endpoint `json:"endpoints"`
}

type errorView struct {
	Error     string   `json:"error"`
	Kind      string   `json:"kind,omitempty"`
	Supported []string `json:"supported,omitempty"`
}

func (a *API) unsupported(w http.ResponseWriter, rejected *upload.UnsupportedError) {
	supported := a.Uploads.Accept.Names()
	message := "this file type is not recognized; supported types: " + strings.Join(supported, ", ")
	if rejected.Kind != "" {
		message = string(rejected.Kind) + " files are recognized but cannot be analyzed yet; supported types: " + strings.Join(supported, ", ")
	}
	a.respond(w, http.StatusUnsupportedMediaType, errorView{Error: message, Kind: string(rejected.Kind), Supported: supported})
}

func (a *API) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/uploads", a.createUpload)
	mux.HandleFunc("POST /api/uploads/sessions", a.beginUpload)
	mux.HandleFunc("GET /api/uploads/sessions/{id}", a.uploadProgress)
	mux.HandleFunc("PUT /api/uploads/sessions/{id}", a.appendUpload)
	mux.HandleFunc("POST /api/uploads/sessions/{id}/complete", a.finishUpload)
	mux.HandleFunc("GET /api/jobs/{id}", a.getJob)
	mux.HandleFunc("DELETE /api/jobs/{id}", a.deleteJob)
	mux.HandleFunc("POST /api/jobs/{id}/retry", a.retryJob)
	mux.HandleFunc("GET /api/jobs/{id}/events", a.streamJob)
	mux.HandleFunc("GET /api/mine", a.listMine)
	mux.HandleFunc("GET /api/queue", a.queueDepth)
	mux.HandleFunc("GET /api/formats", a.listFormats)
}

func (a *API) respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		a.Log.Printf("write response: %v", err)
	}
}

func (a *API) fail(w http.ResponseWriter, status int, message string) {
	a.respond(w, status, errorView{Error: message})
}

const storageRetrySeconds = "900"

func filePart(r *http.Request) (*multipart.Part, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, err
	}
	for {
		part, err := reader.NextPart()
		if err != nil {
			return nil, err
		}
		if part.FormName() == fileField {
			return part, nil
		}
	}
}

func (a *API) uploadFailure(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	var rejected *upload.UnsupportedError
	switch {
	case errors.Is(err, upload.ErrTooLarge), errors.As(err, &tooLarge):
		a.fail(w, http.StatusRequestEntityTooLarge, "file exceeds the size limit")
	case errors.As(err, &rejected):
		a.unsupported(w, rejected)
	case errors.Is(err, upload.ErrEmpty):
		a.fail(w, http.StatusBadRequest, "file is empty")
	case errors.Is(err, upload.ErrNoSession):
		a.fail(w, http.StatusNotFound, "upload session not found")
	case errors.Is(err, upload.ErrTooManySessions):
		a.fail(w, http.StatusTooManyRequests, "finish or wait out your unfinished uploads before starting another")
	case errors.Is(err, upload.ErrIncomplete):
		a.fail(w, http.StatusConflict, "upload is not complete")
	case errors.Is(err, upload.ErrStorageFull):
		a.Log.Printf("upload refused: %v", err)
		w.Header().Set("Retry-After", storageRetrySeconds)
		a.fail(w, http.StatusInsufficientStorage, "storage is nearly full; try again later")
	default:
		a.Log.Printf("upload failed: %v", err)
		a.fail(w, http.StatusInternalServerError, "upload could not be stored")
	}
}

func (a *API) admit(w http.ResponseWriter, r *http.Request, req queue.Request) (*queue.Pass, bool) {
	pass, err := a.Limiter.Admit(r.Context(), req)
	if err != nil {
		a.refuse(w, err)
		return nil, false
	}
	return pass, true
}

func (a *API) pace(w http.ResponseWriter, r *http.Request) bool {
	if err := paced(w, r, a.BodyPace); err != nil {
		a.Log.Printf("pace upload body: %v", err)
		a.fail(w, http.StatusInternalServerError, "upload could not be accepted")
		return false
	}
	return true
}

func (a *API) refuse(w http.ResponseWriter, err error) {
	var limited *queue.LimitedError
	switch {
	case errors.Is(err, queue.ErrQueueFull):
		w.Header().Set("Retry-After", "60")
		a.fail(w, http.StatusServiceUnavailable, "the analysis queue is full, try again shortly")
	case errors.As(err, &limited):
		w.Header().Set("Retry-After", strconv.Itoa(int(limited.RetryAfter.Seconds())))
		a.fail(w, http.StatusTooManyRequests, limited.Reason)
	default:
		a.Log.Printf("rate check: %v", err)
		a.fail(w, http.StatusInternalServerError, "upload could not be accepted")
	}
}

func (a *API) createUpload(w http.ResponseWriter, r *http.Request) {
	if !a.pace(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, a.Uploads.MaxBytes+multipartOverhead)
	owner, known := knownOwner(r)
	request := queue.Request{Owner: owner, ClientIP: a.clientIP(r), PlatformKey: true}
	pass, admitted := a.admit(w, r, request)
	if !admitted {
		return
	}
	defer pass.Release()
	part, err := filePart(r)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			a.uploadFailure(w, err)
			return
		}
		a.fail(w, http.StatusBadRequest, `expected multipart form data with a "file" field`)
		return
	}
	issued := ""
	if !known {
		if owner, issued, err = a.issueOwner(w, r); err != nil {
			a.Log.Printf("issue owner: %v", err)
			a.fail(w, http.StatusInternalServerError, "could not start a session")
			return
		}
		request.Owner = owner
	}
	saved, err := a.Uploads.Receive(r.Context(), owner, part.FileName(), part)
	if err != nil {
		a.uploadFailure(w, err)
		return
	}
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		a.Log.Printf("drain upload body: %v", err)
	}
	a.enqueue(w, r, saved, owner, issued, &request)
}

const rerunParameter = "rerun"

func (a *API) reuse(w http.ResponseWriter, r *http.Request, saved store.Upload, owner, issued string) bool {
	if r.URL.Query().Get(rerunParameter) == "1" {
		return false
	}
	earlier, err := a.Store.ReusableJob(r.Context(), owner, saved.SHA256)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	if err != nil {
		a.Log.Printf("find earlier job: %v", err)
		return false
	}
	if err := a.Uploads.Discard(r.Context(), saved); err != nil {
		a.Log.Printf("discard duplicate upload: %v", err)
	}
	a.respond(w, http.StatusOK, createdView{
		JobID: earlier, OwnerToken: issued, Reused: true,
		Upload: uploadView{SHA256: saved.SHA256, Filename: saved.Filename, Kind: saved.Kind, Size: saved.Size, ExpiresAt: saved.ExpiresAt.UTC()},
	})
	return true
}

const takenDownMessage = "this file was taken down after a report and cannot be analyzed again; appeals go to " + appealAddress

const appealAddress = "hello@wqu.guru"

func (a *API) refuseTakenDown(w http.ResponseWriter) {
	a.fail(w, http.StatusUnavailableForLegalReasons, takenDownMessage)
}

func (a *API) blockedSample(w http.ResponseWriter, r *http.Request, saved store.Upload) bool {
	taken, err := a.Store.SampleTakenDown(r.Context(), saved.SHA256)
	if err != nil {
		a.Log.Printf("check takedown: %v", err)
		return false
	}
	if !taken {
		return false
	}
	a.discardBlocked(r, saved)
	a.refuseTakenDown(w)
	return true
}

func (a *API) discardBlocked(r *http.Request, saved store.Upload) {
	if err := a.Uploads.Discard(r.Context(), saved); err != nil {
		a.Log.Printf("discard taken-down upload: %v", err)
	}
}

func (a *API) enqueue(w http.ResponseWriter, r *http.Request, saved store.Upload, owner, issued string, record *queue.Request) {
	if a.blockedSample(w, r, saved) {
		return
	}
	if a.reuse(w, r, saved, owner, issued) {
		return
	}
	jobID, err := upload.NewID()
	if err != nil {
		a.Log.Printf("enqueue job: %v", err)
		a.fail(w, http.StatusInternalServerError, "analysis could not be queued")
		return
	}
	if err := a.Store.CreateJob(r.Context(), store.Job{ID: jobID, UploadID: saved.ID, Owner: owner, CreatedAt: a.Now()}, nil); err != nil {
		if errors.Is(err, store.ErrTakenDown) {
			a.discardBlocked(r, saved)
			a.refuseTakenDown(w)
			return
		}
		a.Log.Printf("enqueue job: %v", err)
		a.fail(w, http.StatusInternalServerError, "analysis could not be queued")
		return
	}
	if record != nil {
		if err := a.Limiter.Record(r.Context(), *record); err != nil {
			a.Log.Printf("record rate event: %v", err)
		}
	}
	a.respond(w, http.StatusCreated, createdView{
		JobID:      jobID,
		KeySource:  store.KeyPlatform,
		OwnerToken: issued,
		Upload:     uploadView{SHA256: saved.SHA256, Filename: saved.Filename, Kind: saved.Kind, Size: saved.Size, ExpiresAt: saved.ExpiresAt.UTC()},
	})
}

func (a *API) visibleJob(r *http.Request) (store.Job, bool, error) {
	job, err := a.Store.GetJob(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		return store.Job{}, false, nil
	}
	if err != nil {
		return store.Job{}, false, err
	}
	owner, known := knownOwner(r)
	if known && owner == job.Owner {
		return job, true, nil
	}
	return store.Job{}, false, nil
}

func (a *API) getJob(w http.ResponseWriter, r *http.Request) {
	job, visible, err := a.visibleJob(r)
	if err != nil {
		a.Log.Printf("get job: %v", err)
		a.fail(w, http.StatusInternalServerError, "job could not be loaded")
		return
	}
	if !visible {
		a.fail(w, http.StatusNotFound, "job not found")
		return
	}
	position, err := a.Store.QueuePosition(r.Context(), job.ID)
	if err != nil {
		a.Log.Printf("queue position: %v", err)
		a.fail(w, http.StatusInternalServerError, "job could not be loaded")
		return
	}
	findings, err := a.Store.Findings(r.Context(), job.ID, 0)
	if err != nil {
		a.Log.Printf("list findings: %v", err)
		a.fail(w, http.StatusInternalServerError, "job could not be loaded")
		return
	}
	if findings == nil {
		findings = []store.Finding{}
	}
	uploaded, err := a.Store.GetUpload(r.Context(), job.UploadID)
	if err != nil {
		a.Log.Printf("load upload: %v", err)
		a.fail(w, http.StatusInternalServerError, "job could not be loaded")
		return
	}
	owner, known := knownOwner(r)
	mine := known && owner == job.Owner
	file := jobUploadView{SHA256: uploaded.SHA256, Kind: uploaded.Kind, Size: uploaded.Size}
	keySource := ""
	if mine {
		expires := uploaded.ExpiresAt.UTC()
		file.Filename, file.ExpiresAt, keySource = uploaded.Filename, &expires, job.KeySource
	}
	view := a.outlookOf(r.Context(), job, uploaded.Kind, uploaded.Size)
	if view.Counted {
		position = view.Position
	}
	if !mine {
		view.OwnKey = nil
	}
	a.respond(w, http.StatusOK, jobView{
		Expected: view.Expected, Ahead: view.Ahead,
		Mine: mine, TakenDown: job.TakenDown, KeySource: keySource, Upload: file,
		ID: job.ID, Status: job.Status, QueuePosition: position, WaitSeconds: view.Wait, OwnKeyWait: view.OwnKey,
		Error: job.Error, Report: job.Report, Steps: job.Steps, SpentUSD: job.SpentUSD,
		CreatedAt: job.CreatedAt, StartedAt: job.StartedAt, FinishedAt: job.FinishedAt, Findings: findings, Endpoints: EndpointsOf(findings),
		Redactions: job.Redactions, Overview: json.RawMessage(job.Overview),
	})
}

func (a *API) deleteJob(w http.ResponseWriter, r *http.Request) {
	owner, known := knownOwner(r)
	if !known {
		a.fail(w, http.StatusNotFound, "job not found")
		return
	}
	orphan, err := a.Store.DeleteJob(r.Context(), r.PathValue("id"), owner, a.Now())
	switch {
	case errors.Is(err, store.ErrNotFound):
		a.fail(w, http.StatusNotFound, "job not found")
		return
	case errors.Is(err, store.ErrJobRunning):
		a.fail(w, http.StatusConflict, "a running analysis cannot be deleted; wait until it ends")
		return
	case err != nil:
		a.Log.Printf("delete job: %v", err)
		a.fail(w, http.StatusInternalServerError, "job could not be deleted")
		return
	}
	if orphan != nil {
		if err := a.Uploads.Discard(r.Context(), *orphan); err != nil {
			a.Log.Printf("discard upload %s, left to the sweeper: %v", orphan.ID, err)
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) retryJob(w http.ResponseWriter, r *http.Request) {
	owner, known := knownOwner(r)
	job, err := a.Store.GetJob(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && (!known || job.Owner != owner)) {
		a.fail(w, http.StatusNotFound, "job not found")
		return
	}
	if err != nil {
		a.Log.Printf("load job: %v", err)
		a.fail(w, http.StatusInternalServerError, "job could not be loaded")
		return
	}
	if job.TakenDown {
		a.refuseTakenDown(w)
		return
	}
	if !terminal(job.Status) || job.Status == store.StatusCompleted {
		a.fail(w, http.StatusConflict, "only an analysis that ended without completing can be retried")
		return
	}
	saved, err := a.Store.GetUpload(r.Context(), job.UploadID)
	if err != nil {
		a.Log.Printf("load upload: %v", err)
		a.fail(w, http.StatusInternalServerError, "job could not be loaded")
		return
	}
	if saved.DeletedAt != nil || !saved.ExpiresAt.After(a.Now()) || !a.Uploads.Present(saved) {
		a.fail(w, http.StatusGone, "the original file has been deleted; upload it again")
		return
	}
	request := queue.Request{Owner: owner, ClientIP: a.clientIP(r), PlatformKey: true}
	pass, admitted := a.admit(w, r, request)
	if !admitted {
		return
	}
	defer pass.Release()
	jobID, err := upload.NewID()
	if err != nil {
		a.Log.Printf("enqueue job: %v", err)
		a.fail(w, http.StatusInternalServerError, "analysis could not be queued")
		return
	}
	if err := a.Store.CreateJob(r.Context(), store.Job{ID: jobID, UploadID: saved.ID, Owner: owner, CreatedAt: a.Now()}, nil); err != nil {
		if errors.Is(err, store.ErrTakenDown) {
			a.refuseTakenDown(w)
			return
		}
		a.Log.Printf("enqueue job: %v", err)
		a.fail(w, http.StatusInternalServerError, "analysis could not be queued")
		return
	}
	if err := a.Limiter.Record(r.Context(), request); err != nil {
		a.Log.Printf("record rate event: %v", err)
	}
	a.respond(w, http.StatusCreated, createdView{
		JobID: jobID, KeySource: store.KeyPlatform,
		Upload: uploadView{SHA256: saved.SHA256, Filename: saved.Filename, Kind: saved.Kind, Size: saved.Size, ExpiresAt: saved.ExpiresAt.UTC()},
	})
}
