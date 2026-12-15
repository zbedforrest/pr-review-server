package gcs

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/depwatch/depwatchtest"
)

func TestArchiveExistingCountsItsRequestsAndAMissingObjectIsNotAFailure(t *testing.T) {
	w := depwatchtest.Install(t)
	t.Setenv("REVIEW_HISTORY_ARCHIVE", "true")
	attrsStatus, copyStatus := http.StatusNotFound, http.StatusForbidden
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		status := attrsStatus
		if strings.Contains(r.URL.Path, "/rewriteTo/") {
			status = copyStatus
		}
		rw.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = io.WriteString(rw, `{"name":"review.html","bucket":"reviews","updated":"2026-01-05T12:00:00Z","done":true,"resource":{"name":"archived","bucket":"reviews"}}`)
			return
		}
		_, _ = io.WriteString(rw, `{"error":{"message":"fixture"}}`)
	}))
	defer srv.Close()
	client, err := storage.NewClient(context.Background(), option.WithEndpoint(srv.URL+"/storage/v1/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	c := &Client{bucket: client.Bucket("reviews"), bucketName: "reviews"}

	c.archiveExisting(context.Background(), "review.html")
	if s := depwatchtest.Stats(w, depwatch.GCS); s.Calls != 1 || s.Failures != 0 {
		t.Fatalf("gcs after a missing object = %+v", s)
	}
	attrsStatus = http.StatusOK
	c.archiveExisting(context.Background(), "review.html")
	if s := depwatchtest.Stats(w, depwatch.GCS); s.Calls != 3 || s.Failures != 1 {
		t.Fatalf("gcs after a refused copy = %+v", s)
	}
	copyStatus = http.StatusOK
	c.archiveExisting(context.Background(), "review.html")
	attrsStatus = http.StatusForbidden
	c.archiveExisting(context.Background(), "review.html")
	if s := depwatchtest.Stats(w, depwatch.GCS); s.Calls != 6 || s.Failures != 2 {
		t.Fatalf("gcs = %+v", s)
	}
}
