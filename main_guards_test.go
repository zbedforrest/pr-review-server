package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefuseImplicitDevMode(t *testing.T) {
	tests := []struct {
		name     string
		kService string
		devMode  string
		isDev    bool
		want     bool
	}{
		{name: "cloud run with implicit dev mode", kService: "prism", devMode: "", isDev: true, want: true},
		{name: "cloud run with DEV_MODE set to something else", kService: "prism", devMode: "yes", isDev: true, want: true},
		{name: "cloud run with explicit dev mode", kService: "prism", devMode: "true", isDev: true, want: false},
		{name: "cloud run in production mode", kService: "prism", devMode: "", isDev: false, want: false},
		{name: "local implicit dev mode", kService: "", devMode: "", isDev: true, want: false},
		{name: "local production mode", kService: "", devMode: "", isDev: false, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := refuseImplicitDevMode(tt.kService, tt.devMode, tt.isDev); got != tt.want {
				t.Errorf("refuseImplicitDevMode(%q, %q, %v) = %v, want %v", tt.kService, tt.devMode, tt.isDev, got, tt.want)
			}
		})
	}
}

func TestRefuseOpenOrg(t *testing.T) {
	tests := []struct {
		name    string
		orgName string
		isDev   bool
		want    bool
	}{
		{name: "production without an org", orgName: "", isDev: false, want: true},
		{name: "production with an org", orgName: "acme", isDev: false, want: false},
		{name: "dev mode without an org", orgName: "", isDev: true, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := refuseOpenOrg(tt.orgName, tt.isDev); got != tt.want {
				t.Errorf("refuseOpenOrg(%q, %v) = %v, want %v", tt.orgName, tt.isDev, got, tt.want)
			}
		})
	}
}

func TestAppKeyFileWarning(t *testing.T) {
	tests := []struct {
		name                 string
		keyPath              string
		conventionalReadable bool
		isDev                bool
		wantPath             string
	}{
		{name: "production with the path variable set", keyPath: "/secrets/key", wantPath: "/secrets/key"},
		{name: "production inline key with the old mount still readable", conventionalReadable: true, wantPath: conventionalAppKeyPath},
		{name: "production inline key only"},
		{name: "dev mode key from a file", keyPath: "/secrets/key", conventionalReadable: true, isDev: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := appKeyFileWarning(tt.keyPath, tt.conventionalReadable, tt.isDev)
			if (got != "") != (tt.wantPath != "") || !strings.Contains(got, tt.wantPath) {
				t.Errorf("appKeyFileWarning(%q, %v, %v) = %q, want a warning naming %q", tt.keyPath, tt.conventionalReadable, tt.isDev, got, tt.wantPath)
			}
		})
	}
}

func TestFileReadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "latest")
	if fileReadable(path) {
		t.Fatal("missing file reported readable")
	}
	if err := os.WriteFile(path, []byte("pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !fileReadable(path) {
		t.Fatal("readable file reported unreadable")
	}
}
