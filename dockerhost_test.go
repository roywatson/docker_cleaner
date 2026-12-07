package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeContext creates a Docker context named name with the given endpoint
// host under configDir, laid out as the docker CLI stores it.
func writeContext(t *testing.T, configDir, name, host string, tls bool) {
	t.Helper()
	sum := sha256.Sum256([]byte(name))
	id := hex.EncodeToString(sum[:])
	meta := filepath.Join(configDir, "contexts", "meta", id)
	if err := os.MkdirAll(meta, 0o700); err != nil {
		t.Fatal(err)
	}
	data := `{"Name":"` + name + `","Endpoints":{"docker":{"Host":"` + host + `","SkipTLSVerify":false}}}`
	if err := os.WriteFile(filepath.Join(meta, "meta.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if tls {
		if err := os.MkdirAll(filepath.Join(configDir, "contexts", "tls", id, "docker"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func writeConfig(t *testing.T, configDir, json string) {
	t.Helper()
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(json), 0o600); err != nil {
		t.Fatal(err)
	}
}

func homeFunc(dir string) func() (string, error) {
	return func() (string, error) { return dir, nil }
}

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func TestResolveDockerHost(t *testing.T) {
	home := t.TempDir()
	dotDocker := filepath.Join(home, ".docker")
	writeConfig(t, dotDocker, `{"auths":{},"currentContext":"desktop-linux"}`)
	writeContext(t, dotDocker, "desktop-linux", "unix:///home/me/.docker/run/docker.sock", false)
	writeContext(t, dotDocker, "remote", "tcp://build.example:2375", false)
	writeContext(t, dotDocker, "secure", "tcp://secure.example:2376", true)
	writeContext(t, dotDocker, "empty", "", false)
	writeContext(t, dotDocker, "over-ssh", "ssh://me@build.example", false)

	altConfig := filepath.Join(t.TempDir(), "alt")
	writeConfig(t, altConfig, `{"currentContext":"alt-ctx"}`)
	writeContext(t, altConfig, "alt-ctx", "unix:///alt.sock", false)

	tests := []struct {
		name       string
		env        map[string]string
		home       string
		wantHost   string
		wantSource string
		wantErr    string
	}{
		{name: "DOCKER_HOST wins", env: map[string]string{"DOCKER_HOST": "tcp://x:1", "DOCKER_CONTEXT": "remote"}, home: home, wantSource: "DOCKER_HOST"},
		{name: "current context", home: home, wantHost: "unix:///home/me/.docker/run/docker.sock", wantSource: `current context "desktop-linux"`},
		{name: "DOCKER_CONTEXT overrides config", env: map[string]string{"DOCKER_CONTEXT": "remote"}, home: home, wantHost: "tcp://build.example:2375", wantSource: `DOCKER_CONTEXT "remote"`},
		{name: "default context", env: map[string]string{"DOCKER_CONTEXT": "default"}, home: home, wantSource: "default"},
		{name: "no config file", home: t.TempDir(), wantSource: "default"},
		{name: "DOCKER_CONFIG", env: map[string]string{"DOCKER_CONFIG": altConfig}, home: home, wantHost: "unix:///alt.sock", wantSource: `current context "alt-ctx"`},
		{name: "unknown context", env: map[string]string{"DOCKER_CONTEXT": "nope"}, home: home, wantErr: `Docker context "nope"`},
		{name: "TLS context refused", env: map[string]string{"DOCKER_CONTEXT": "secure"}, home: home, wantErr: "TLS certificates"},
		{name: "ssh context refused", env: map[string]string{"DOCKER_CONTEXT": "over-ssh"}, home: home, wantErr: "uses SSH"},
		{name: "ssh DOCKER_HOST refused", env: map[string]string{"DOCKER_HOST": "ssh://me@build.example"}, home: home, wantErr: "(from DOCKER_HOST) uses SSH"},
		{name: "context without endpoint", env: map[string]string{"DOCKER_CONTEXT": "empty"}, home: home, wantErr: "no Docker endpoint"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, source, err := resolveDockerHost(env(tt.env), homeFunc(tt.home))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || host != tt.wantHost || source != tt.wantSource {
				t.Errorf("got (%q, %q, %v), want (%q, %q)", host, source, err, tt.wantHost, tt.wantSource)
			}
		})
	}
}

func TestResolveDockerHostBadConfigJSON(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, filepath.Join(home, ".docker"), `{not json`)
	if _, _, err := resolveDockerHost(env(nil), homeFunc(home)); err == nil || !strings.Contains(err.Error(), "reading Docker config") {
		t.Errorf("err = %v, want a config read error", err)
	}
}

func TestResolveDockerHostHomeDir(t *testing.T) {
	noHome := func() (string, error) { return "", errors.New("$HOME is not defined") }

	// Without a home directory and without DOCKER_CONFIG, say so rather than
	// look in ./.docker.
	if _, _, err := resolveDockerHost(env(nil), noHome); err == nil || !strings.Contains(err.Error(), "set DOCKER_CONFIG or DOCKER_HOST") {
		t.Errorf("err = %v, want a clear error", err)
	}
	// The home directory isn't needed when DOCKER_HOST or DOCKER_CONFIG is set.
	if _, _, err := resolveDockerHost(env(map[string]string{"DOCKER_HOST": "unix:///x.sock"}), noHome); err != nil {
		t.Errorf("with DOCKER_HOST: %v", err)
	}
	if _, _, err := resolveDockerHost(env(map[string]string{"DOCKER_CONFIG": t.TempDir()}), noHome); err != nil {
		t.Errorf("with DOCKER_CONFIG: %v", err)
	}
}
