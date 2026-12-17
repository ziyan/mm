package client

import (
	"testing"

	"github.com/ziyan/mm/internal/config"
)

func TestNewInstallsReadonlyTransport(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", directory)

	configuration := &config.Config{Profiles: map[string]config.ServerProfile{}}
	configuration.SetProfile("ro", config.ServerProfile{
		URL:      "https://mm.example.com",
		Token:    "tok",
		Readonly: true,
	})
	configuration.SetProfile("rw", config.ServerProfile{
		URL:   "https://mm.example.com",
		Token: "tok",
	})

	configuration.ActiveProfile = "ro"
	if err := configuration.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	apiClient, server, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	if !server.Readonly {
		t.Fatalf("server.Readonly = false, want true")
	}
	if _, ok := apiClient.HTTPClient.Transport.(*readonlyTransport); !ok {
		t.Fatalf("HTTPClient.Transport = %T, want *readonlyTransport", apiClient.HTTPClient.Transport)
	}

	configuration.ActiveProfile = "rw"
	if err := configuration.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	apiClient, server, err = New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	if server.Readonly {
		t.Fatalf("server.Readonly = true, want false")
	}
	if _, ok := apiClient.HTTPClient.Transport.(*readonlyTransport); ok {
		t.Fatalf("HTTPClient.Transport should not be *readonlyTransport for writable profile")
	}
}

func TestWebSocketUrl(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"https://mm.example.com", "wss://mm.example.com"},
		{"http://mm.example.com", "ws://mm.example.com"},
		{"https://mm.example.com/", "wss://mm.example.com"},
		{"mm.example.com", "wss://mm.example.com"},
		{"http://localhost:8065", "ws://localhost:8065"},
	}
	for _, tt := range tests {
		got := WebSocketURL(tt.input)
		if got != tt.want {
			t.Errorf("WebSocketURL(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestSelectServerOverrides(t *testing.T) {
	profile := config.ServerProfile{URL: "https://mm.example.com", Token: "saved", Username: "alice", TeamID: "team1", Readonly: true}
	tests := []struct {
		name       string
		hasProfile bool
		serverUrl  string
		token      string
		wantUrl    string
		wantToken  string
		wantTeamId string
		wantErr    bool
	}{
		{"none", true, "", "", "https://mm.example.com", "saved", "team1", false},
		{"token only", true, "", "other", "https://mm.example.com", "other", "team1", false},
		{"same server", true, "mm.example.com/", "", "https://mm.example.com", "saved", "team1", false},
		{"other server without token", true, "https://other.example.com", "", "", "", "", true},
		{"other server with token", true, "other.example.com", "other", "https://other.example.com", "other", "", false},
		{"both without a profile", false, "http://localhost:8065", "other", "http://localhost:8065", "other", "", false},
		{"token without a profile", false, "", "other", "", "", "", true},
	}
	defer SetOverrides("", "")
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configuration := &config.Config{Profiles: map[string]config.ServerProfile{}}
			if test.hasProfile {
				configuration.SetProfile("work", profile)
			}
			savedProfile := configuration.Profiles["work"]
			SetOverrides(test.serverUrl, test.token)
			server, err := selectServer(configuration)
			if (err != nil) != test.wantErr {
				t.Fatalf("selectServer() error = %v, wantErr %v", err, test.wantErr)
			}
			if test.wantErr {
				return
			}
			if server.URL != test.wantUrl || server.Token != test.wantToken || server.TeamID != test.wantTeamId {
				t.Errorf("selectServer() = %+v", *server)
			}
			if server.Readonly != test.hasProfile {
				t.Errorf("Readonly = %v, want %v", server.Readonly, test.hasProfile)
			}
			if configuration.Profiles["work"] != savedProfile {
				t.Error("the saved profile was changed")
			}
		})
	}
}

func TestNormalizeServerUrl(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"mm.example.com", "https://mm.example.com"},
		{"httpbin.example.com", "https://httpbin.example.com"},
		{"HTTP://MM.Example.com:8065/", "http://mm.example.com:8065"},
		{"https://mm.example.com/Chat/", "https://mm.example.com/Chat"},
	}
	for _, test := range tests {
		if got := NormalizeServerUrl(test.input); got != test.want {
			t.Errorf("NormalizeServerUrl(%q) = %q, want %q", test.input, got, test.want)
		}
	}
}
