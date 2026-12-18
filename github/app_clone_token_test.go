package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCloneTokenIsScopedToOneRepoWithContentsRead(t *testing.T) {
	var mints int32
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/example/installation":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 100})
		case r.URL.Path == "/repos/nobody/repo/installation":
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			atomic.AddInt32(&mints, 1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			bodies = append(bodies, body)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "scoped", "expires_at": time.Now().Add(time.Hour)})
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := &Client{}
	c.SetAppClient(newTestAppClient(t, srv.URL))

	for i := 0; i < 2; i++ {
		tok, err := c.CloneToken(context.Background(), "acme", "example")
		if err != nil || tok != "scoped" {
			t.Fatalf("CloneToken = %q, %v", tok, err)
		}
	}
	if mints != 1 {
		t.Fatalf("mints = %d, want the scoped token cached", mints)
	}
	want := map[string]any{"repositories": []any{"example"}, "permissions": map[string]any{"contents": "read"}}
	if !reflect.DeepEqual(bodies[0], want) {
		t.Fatalf("mint body = %v, want %v", bodies[0], want)
	}

	tok, err := c.CloneToken(context.Background(), "nobody", "repo")
	if err != nil || tok != "" {
		t.Fatalf("uninstalled repo CloneToken = %q, %v, want an anonymous fetch", tok, err)
	}
}

func TestInstallationTokenMintKeepsAnEmptyBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > 0 {
			t.Errorf("full installation token request has a body")
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "full", "expires_at": time.Now().Add(time.Hour)})
	}))
	defer srv.Close()
	if tok, err := newTestAppClient(t, srv.URL).GetToken(context.Background()); err != nil || tok != "full" {
		t.Fatalf("GetToken = %q, %v", tok, err)
	}
}
