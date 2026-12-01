package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestCompletedAnalysisStaysPrivateAndCanBeDeleted(t *testing.T) {
	f := newFixture(t)
	job := f.upload(t, "")
	f.finish(t, job.JobID)
	path := "/api/jobs/" + job.JobID
	if response, body := f.do(t, http.MethodGet, path, job.OwnerToken, "", nil); response.StatusCode != http.StatusOK || !strings.Contains(string(body), `"report":"r"`) {
		t.Fatalf("owner cannot read report: %d %s", response.StatusCode, body)
	}
	for _, suffix := range []string{"", "/events"} {
		if response, _ := f.do(t, http.MethodGet, path+suffix, "", "", nil); response.StatusCode != http.StatusNotFound {
			t.Fatalf("anonymous reader can access %s: %d", suffix, response.StatusCode)
		}
	}
	if response, body := f.do(t, http.MethodDelete, path, job.OwnerToken, "", nil); response.StatusCode != http.StatusNoContent {
		t.Fatalf("owner cannot delete completed report: %d %s", response.StatusCode, body)
	}
	if response, _ := f.do(t, http.MethodGet, path, job.OwnerToken, "", nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted report is still readable: %d", response.StatusCode)
	}
}

func TestPublicCatalogEndpointsAreRemoved(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{"/api/public", "/api/public/facets", "/api/apps", "/api/apps/00000000000000000000000000000000"} {
		if response, _ := f.do(t, http.MethodGet, path, "", "", nil); response.StatusCode != http.StatusNotFound {
			t.Fatalf("removed endpoint %s returns %d", path, response.StatusCode)
		}
	}
}

func TestPrivateListKeepsOlderRecordsAndTheirFilenames(t *testing.T) {
	f := newFixture(t)
	first := f.upload(t, "")
	for range 30 {
		f.upload(t, first.OwnerToken)
	}
	response, body := f.do(t, http.MethodGet, "/api/mine", first.OwnerToken, "", nil)
	var list listView
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || len(list.Jobs) != 31 {
		t.Fatalf("incomplete private history: %d %s", response.StatusCode, body)
	}
	for _, item := range list.Jobs {
		if item.AppName != "app.apk" {
			t.Fatalf("filename missing: %+v", item)
		}
	}
	_, body = f.do(t, http.MethodGet, "/api/mine", "", "", nil)
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Jobs) != 0 {
		t.Fatal("anonymous reader received private history")
	}
}
