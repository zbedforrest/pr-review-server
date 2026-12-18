package main

import "testing"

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

func TestWarnAppKeyFile(t *testing.T) {
	tests := []struct {
		name      string
		inlineKey string
		keyPath   string
		isDev     bool
		want      bool
	}{
		{name: "production key from a file", keyPath: "/secrets/key", want: true},
		{name: "production key from the environment", inlineKey: "pem", keyPath: "/secrets/key", want: false},
		{name: "production key only from the environment", inlineKey: "pem", want: false},
		{name: "dev mode key from a file", keyPath: "/secrets/key", isDev: true, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := warnAppKeyFile(tt.inlineKey, tt.keyPath, tt.isDev); got != tt.want {
				t.Errorf("warnAppKeyFile(%q, %q, %v) = %v, want %v", tt.inlineKey, tt.keyPath, tt.isDev, got, tt.want)
			}
		})
	}
}
