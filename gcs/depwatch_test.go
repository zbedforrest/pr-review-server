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
	if s := depwatchtest.Stats(w, depwatch.GCS); s.Calls != 6 || s.Failures != 2 || depwatchtest.Codes(w, depwatch.GCS) != "http_4xx 2" {
		t.Fatalf("gcs = %+v", s)
	}
}

func TestReadsAreCountedAndAMissingObjectIsNotAFailure(t *testing.T) {
	w := depwatchtest.Install(t)
	status := http.StatusNotFound
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		switch {
		case status != http.StatusOK:
			_, _ = io.WriteString(rw, `{"error":{"message":"fixture"}}`)
		case strings.HasSuffix(r.URL.Path, "/o"):
			_, _ = io.WriteString(rw, `{"items":[{"name":"acme_example_7_abc1234.html","bucket":"reviews"}]}`)
		default:
			_, _ = io.WriteString(rw, `{"name":"acme_example_7_abc1234.html","bucket":"reviews"}`)
		}
	}))
	defer srv.Close()
	client, err := storage.NewClient(context.Background(), option.WithEndpoint(srv.URL+"/storage/v1/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	c := &Client{bucket: client.Bucket("reviews"), bucketName: "reviews"}
	ctx := context.Background()

	if exists, err := c.ReviewExists(ctx, "acme", "example", 7, "abc1234"); exists || err != nil {
		t.Fatalf("exists=%t err=%v for a missing object", exists, err)
	}
	if _, err := c.GetReviewContent(ctx, "acme_example_7_abc1234.html"); err == nil || !strings.Contains(err.Error(), "review not found") {
		t.Fatalf("err = %v", err)
	}
	if s := depwatchtest.Stats(w, depwatch.GCS); s.Calls != 2 || s.Failures != 0 {
		t.Fatalf("gcs after two missing objects = %+v", s)
	}

	status = http.StatusOK
	if exists, err := c.ReviewExists(ctx, "acme", "example", 7, "abc1234"); !exists || err != nil {
		t.Fatalf("exists=%t err=%v", exists, err)
	}
	if reviews, err := c.ListReviewsForPR(ctx, "acme", "example", 7); err != nil || len(reviews) != 1 {
		t.Fatalf("reviews=%v err=%v", reviews, err)
	}
	if _, err := c.GetReviewContent(ctx, "acme_example_7_abc1234.html"); err != nil {
		t.Fatal(err)
	}
	if s := depwatchtest.Stats(w, depwatch.GCS); s.Calls != 5 || s.Failures != 0 {
		t.Fatalf("gcs after three reads = %+v", s)
	}

	status = http.StatusForbidden
	if _, err := c.ReviewExists(ctx, "acme", "example", 7, "abc1234"); err == nil {
		t.Fatal("a refused check succeeded")
	}
	if _, err := c.ListReviewsForPR(ctx, "acme", "example", 7); err == nil {
		t.Fatal("a refused list succeeded")
	}
	if _, err := c.GetReviewContent(ctx, "acme_example_7_abc1234.html"); err == nil {
		t.Fatal("a refused read succeeded")
	}
	if s := depwatchtest.Stats(w, depwatch.GCS); s.Calls != 8 || s.Failures != 3 || depwatchtest.Codes(w, depwatch.GCS) != "http_4xx 3" {
		t.Fatalf("gcs = %+v", s)
	}
}
