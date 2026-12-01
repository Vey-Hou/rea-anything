package httpapi

import (
	"encoding/json"
	"net/http"
	"time"

	"rea-anything/server/internal/estimate"
	"rea-anything/server/internal/filekind"
	"rea-anything/server/internal/profile"
	"rea-anything/server/internal/store"
)

const maxRequestBody = 8 << 10

type listingView struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	AppName    string     `json:"app_name,omitempty"`
	Headline   string     `json:"headline,omitempty"`
	Kind       string     `json:"kind"`
	Size       int64      `json:"size"`
	Categories []string   `json:"categories"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Error      string     `json:"error,omitempty"`
	TakenDown  bool       `json:"taken_down,omitempty"`
	Limited    bool       `json:"limited,omitempty"`
	Origins    int        `json:"origins"`
	Inferred   int        `json:"inferred"`
	AppID      string     `json:"app_id,omitempty"`
	Version    string     `json:"version,omitempty"`
}

type listView struct {
	Jobs []listingView `json:"jobs"`
}

func toListing(item store.Listing) listingView {
	var overview struct {
		AppName     string            `json:"app_name"`
		Headline    string            `json:"headline"`
		Limitations []json.RawMessage `json:"limitations"`
	}
	if item.Job.Overview != "" {
		if err := json.Unmarshal([]byte(item.Job.Overview), &overview); err != nil {
			overview.AppName, overview.Headline, overview.Limitations = "", "", nil
		}
	}
	if overview.AppName == "" {
		overview.AppName = item.Filename
	}
	categories := item.Categories
	if categories == nil {
		categories = []string{}
	}
	view := listingView{
		ID: item.Job.ID, Status: item.Job.Status,
		AppName: overview.AppName, Headline: overview.Headline, Kind: item.Kind, Size: item.Size,
		Categories: categories, CreatedAt: item.Job.CreatedAt, FinishedAt: item.Job.FinishedAt,
		Origins: item.Origins, Inferred: item.Inferred, AppID: item.AppID, Version: item.Version,
	}
	view.Error, view.TakenDown, view.Limited = item.Job.Error, item.Job.TakenDown, len(overview.Limitations) > 0
	return view
}

func (a *API) respondList(w http.ResponseWriter, items []store.Listing, err error) {
	if err != nil {
		a.Log.Printf("list jobs: %v", err)
		a.fail(w, http.StatusInternalServerError, "jobs could not be listed")
		return
	}
	views := make([]listingView, 0, len(items))
	for _, item := range items {
		views = append(views, toListing(item))
	}
	a.respond(w, http.StatusOK, listView{Jobs: views})
}

func (a *API) listMine(w http.ResponseWriter, r *http.Request) {
	owner, known := knownOwner(r)
	if !known {
		a.respond(w, http.StatusOK, listView{Jobs: []listingView{}})
		return
	}
	items, err := a.Store.ListByOwner(r.Context(), owner)
	a.respondList(w, items, err)
}

type intakeView struct {
	Queued            int      `json:"queued"`
	Running           int      `json:"running"`
	WaitSeconds       int      `json:"wait_seconds"`
	OwnKeyWaitSeconds int      `json:"own_key_wait_seconds"`
	Accepted          []string `json:"accepted"`
	MaxUploadBytes    int64    `json:"max_upload_bytes"`
	Links             bool     `json:"links"`
}

func (a *API) queueDepth(w http.ResponseWriter, r *http.Request) {
	queued, err := a.Store.QueuedJobs(r.Context())
	if err != nil {
		a.Log.Printf("queue depth: %v", err)
		a.fail(w, http.StatusInternalServerError, "queue could not be read")
		return
	}
	now, err := a.Store.QueueNow(r.Context())
	if err != nil {
		a.Log.Printf("queue now: %v", err)
		a.fail(w, http.StatusInternalServerError, "queue could not be read")
		return
	}
	waiting := queuedTasks(now, a.Now())
	running := 0
	for _, item := range now {
		if item.Running {
			running++
		}
	}
	lookup := a.rangeLookup(r.Context())
	a.respond(w, http.StatusOK, intakeView{
		Queued:            queued,
		Running:           running,
		WaitSeconds:       estimate.ForLane(waiting, false, a.WorkerLanes, lookup).Wait,
		OwnKeyWaitSeconds: estimate.ForLane(waiting, true, a.WorkerLanes, lookup).Wait,
		Accepted:          a.Uploads.Accept.Names(),
		MaxUploadBytes:    a.Uploads.MaxBytes,
		Links:             false,
	})
}

type formatView struct {
	Kind    string `json:"kind"`
	Support string `json:"support"`
}

func (a *API) listFormats(w http.ResponseWriter, _ *http.Request) {
	known := filekind.All()
	formats := make([]formatView, 0, len(known))
	for _, kind := range known {
		formats = append(formats, formatView{Kind: string(kind), Support: profile.Support(string(kind), a.Uploads.Accept)})
	}
	a.respond(w, http.StatusOK, map[string]any{"formats": formats, "max_upload_bytes": a.Uploads.MaxBytes, "upload_ttl_seconds": int64(a.Uploads.TTL.Seconds())})
}
