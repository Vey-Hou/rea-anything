package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rea-anything/server/internal/store"
)

func TestDispatchRejectsUnknownCommands(t *testing.T) {
	var stderr bytes.Buffer
	if err := dispatch(context.Background(), nil, &stderr); err == nil {
		t.Error("missing command accepted")
	}
	if err := dispatch(context.Background(), []string{"migrate"}, &stderr); err == nil {
		t.Error("unknown command accepted")
	}
}

func TestServeAnswersHealthAndStopsOnCancel(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, listener, newMux()) }()

	resp, err := http.Get("http://" + listener.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if readErr != nil || resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"ok"`)) {
		t.Fatalf("%d %q %v", resp.StatusCode, body, readErr)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}
}

func TestWorkerFailsStaleJobsOnStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	setup := context.Background()
	db, err := store.Open(setup, path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := db.CreateUpload(setup, store.Upload{ID: "u", Owner: "o", SHA256: "s", Filename: "f", Kind: "apk", Size: 1, Path: "p", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateJob(setup, store.Job{ID: "j", UploadID: "u", Owner: "o", CreatedAt: now}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ClaimNextJob(setup, now); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stderr bytes.Buffer
	t.Setenv(keyVariable, "test-key")
	if err := dispatch(ctx, []string{"worker", "-db", path, "-uploads", filepath.Join(filepath.Dir(path), "uploads")}, &stderr); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(setup, path)
	if err != nil {
		t.Fatal(err)
	}
	job, err := db.GetJob(setup, "j")
	if err != nil || job.Status != store.StatusFailed || job.Error != staleJobReason {
		t.Fatalf("%+v %v", job, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAPIRefusesToAcceptKindsWithoutAProfile(t *testing.T) {
	var stderr bytes.Buffer
	path := filepath.Join(t.TempDir(), "app.db")
	err := dispatch(context.Background(), []string{"api", "-db", path, "-addr", "127.0.0.1:0", "-accept", "apk,aab"}, &stderr)
	if err == nil || !strings.Contains(err.Error(), "aab") || !strings.Contains(err.Error(), "apk") {
		t.Fatalf("%v", err)
	}
	if err := dispatch(context.Background(), []string{"api", "-db", path, "-addr", "127.0.0.1:0", "-accept", "exe"}, &stderr); err == nil {
		t.Fatal("an unknown kind was accepted")
	}
}

func TestWorkerTimeScaleIsBounded(t *testing.T) {
	for _, value := range []string{"0.5", "5"} {
		if _, err := parseWorkerFlags([]string{"-time-scale", value}, io.Discard); err == nil {
			t.Fatalf("time-scale %s was accepted", value)
		}
	}
	options, err := parseWorkerFlags([]string{"-time-scale", "2"}, io.Discard)
	if err != nil || options.timeScale != 2 {
		t.Fatalf("%+v %v", options.timeScale, err)
	}
}
