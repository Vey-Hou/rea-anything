package httpapi

import (
	"net/http"
	"testing"
)

func TestCrossSitePageCannotQueueAnalysis(t *testing.T) {
	f := newFixture(t)
	f.headers = map[string]string{"Origin": "https://untrusted.invalid", "Sec-Fetch-Site": "cross-site"}
	response, body := f.post(t, "", "file", "app.apk", apk(t))
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site page can queue an analysis: %d %s", response.StatusCode, body)
	}
}

func TestSameOriginPageCanUpload(t *testing.T) {
	f := newFixture(t)
	f.headers = map[string]string{"Origin": f.server.URL, "Sec-Fetch-Site": "same-origin"}
	response, body := f.post(t, "", "file", "app.apk", apk(t))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("same-origin upload refused: %d %s", response.StatusCode, body)
	}
}
