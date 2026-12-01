package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"rea-anything/server/internal/queue"
	"rea-anything/server/internal/upload"
)

const offsetHeader = "Upload-Offset"

type sessionView struct {
	UploadID   string    `json:"upload_id"`
	Size       int64     `json:"size"`
	Received   int64     `json:"received"`
	PartBytes  int64     `json:"part_bytes"`
	ExpiresAt  time.Time `json:"expires_at"`
	OwnerToken string    `json:"owner_token,omitempty"`
}

func viewOf(state upload.Progress) sessionView {
	return sessionView{UploadID: state.ID, Size: state.Size, Received: state.Received, PartBytes: state.PartBytes, ExpiresAt: state.ExpiresAt.UTC()}
}

func (a *API) beginUpload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Filename string `json:"filename"`
		Size     int64  `json:"size"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		a.fail(w, http.StatusBadRequest, "expected a JSON object with filename and size")
		return
	}
	owner, known := knownOwner(r)
	request := queue.Request{Owner: owner, ClientIP: a.clientIP(r), PlatformKey: true}
	pass, admitted := a.admit(w, r, request)
	if !admitted {
		return
	}
	defer pass.Release()
	issued := ""
	if !known {
		var err error
		if owner, issued, err = a.issueOwner(w, r); err != nil {
			a.Log.Printf("issue owner: %v", err)
			a.fail(w, http.StatusInternalServerError, "could not start a session")
			return
		}
		request.Owner = owner
	}
	state, err := a.Uploads.Begin(r.Context(), owner, body.Filename, body.Size, request.PlatformKey)
	if err != nil {
		a.uploadFailure(w, err)
		return
	}
	if err := a.Limiter.Record(r.Context(), request); err != nil {
		a.Log.Printf("record rate event: %v", err)
	}
	view := viewOf(state)
	view.OwnerToken = issued
	a.respond(w, http.StatusCreated, view)
}

func (a *API) uploadProgress(w http.ResponseWriter, r *http.Request) {
	owner, _ := knownOwner(r)
	state, err := a.Uploads.Progress(r.Context(), r.PathValue("id"), owner)
	if err != nil {
		a.uploadFailure(w, err)
		return
	}
	a.respond(w, http.StatusOK, viewOf(state))
}

func (a *API) appendUpload(w http.ResponseWriter, r *http.Request) {
	owner, _ := knownOwner(r)
	offset, err := strconv.ParseInt(r.Header.Get(offsetHeader), 10, 64)
	if err != nil || offset < 0 {
		a.fail(w, http.StatusBadRequest, "the Upload-Offset header must say where this part starts")
		return
	}
	if !a.pace(w, r) {
		return
	}
	state, err := a.Uploads.Append(r.Context(), r.PathValue("id"), owner, offset, r.Body)
	var wrong *upload.OffsetError
	switch {
	case errors.As(err, &wrong):
		w.Header().Set(offsetHeader, strconv.FormatInt(wrong.Received, 10))
		a.respond(w, http.StatusConflict, viewOf(state))
		return
	case errors.Is(err, upload.ErrNoSession), errors.Is(err, upload.ErrTooLarge), errors.Is(err, upload.ErrStorageFull):
		a.uploadFailure(w, err)
		return
	case err != nil:
		a.Log.Printf("upload part interrupted: %v", err)
		a.fail(w, http.StatusBadRequest, "the part did not arrive completely; ask for the offset and continue")
		return
	}
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		a.Log.Printf("drain upload part: %v", err)
	}
	a.respond(w, http.StatusOK, viewOf(state))
}

func (a *API) finishUpload(w http.ResponseWriter, r *http.Request) {
	owner, _ := knownOwner(r)
	state, err := a.Uploads.Progress(r.Context(), r.PathValue("id"), owner)
	if err != nil {
		a.uploadFailure(w, err)
		return
	}
	if state.Received != state.Size {
		a.uploadFailure(w, upload.ErrIncomplete)
		return
	}
	pass, err := a.Limiter.AdmitActive(r.Context(), owner)
	if err != nil {
		a.refuse(w, err)
		return
	}
	defer pass.Release()
	saved, _, err := a.Uploads.Finish(r.Context(), state.ID, owner)
	if err != nil {
		a.uploadFailure(w, err)
		return
	}
	a.enqueue(w, r, saved, owner, "", nil)
}
