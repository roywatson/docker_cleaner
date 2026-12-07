package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// resolveDockerHost finds the Docker daemon address the way the docker CLI
// does, so the tool works with Docker contexts (e.g. Docker Desktop's
// "desktop-linux") without setting DOCKER_HOST:
//
//  1. DOCKER_HOST, if set, wins; host is "" (the client reads it itself).
//  2. Otherwise the context named by DOCKER_CONTEXT, or else the
//     currentContext in config.json ($DOCKER_CONFIG or ~/.docker).
//  3. No context, or "default": host is "" (the client's default socket).
//
// source says where the address came from, for display.
//
// homeDir is only called if DOCKER_CONFIG isn't set (pass os.UserHomeDir).
func resolveDockerHost(getenv func(string) string, homeDir func() (string, error)) (host, source string, err error) {
	if h := getenv("DOCKER_HOST"); h != "" {
		if err := checkSupportedHost(h, "DOCKER_HOST"); err != nil {
			return "", "", err
		}
		return "", "DOCKER_HOST", nil
	}

	configDir := getenv("DOCKER_CONFIG")
	if configDir == "" {
		home, err := homeDir()
		if err != nil {
			return "", "", fmt.Errorf("finding the Docker config directory: %w; set DOCKER_CONFIG or DOCKER_HOST", err)
		}
		configDir = filepath.Join(home, ".docker")
	}

	name, source := getenv("DOCKER_CONTEXT"), "DOCKER_CONTEXT"
	if name == "" {
		var cfg struct {
			CurrentContext string `json:"currentContext"`
		}
		data, err := os.ReadFile(filepath.Join(configDir, "config.json"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return "", "", fmt.Errorf("reading Docker config: %w", err)
		default:
			if err := json.Unmarshal(data, &cfg); err != nil {
				return "", "", fmt.Errorf("reading Docker config %s: %w", filepath.Join(configDir, "config.json"), err)
			}
		}
		name, source = cfg.CurrentContext, "current context"
	}
	if name == "" || name == "default" {
		return "", "default", nil
	}
	source = fmt.Sprintf("%s %q", source, name)

	// Contexts are stored under the SHA-256 of their name.
	sum := sha256.Sum256([]byte(name))
	id := hex.EncodeToString(sum[:])

	data, err := os.ReadFile(filepath.Join(configDir, "contexts", "meta", id, "meta.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", fmt.Errorf("Docker context %q (from %s) not found", name, source)
	} else if err != nil {
		return "", "", fmt.Errorf("reading Docker context %q: %w", name, err)
	}
	var meta struct {
		Endpoints map[string]struct {
			Host string `json:"Host"`
		} `json:"Endpoints"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", "", fmt.Errorf("reading Docker context %q: %w", name, err)
	}
	host = meta.Endpoints["docker"].Host
	if host == "" {
		return "", "", fmt.Errorf("Docker context %q has no Docker endpoint", name)
	}
	if err := checkSupportedHost(host, source); err != nil {
		return "", "", err
	}

	// TLS client certificates aren't supported; refuse rather than connect
	// without them.
	if _, err := os.Stat(filepath.Join(configDir, "contexts", "tls", id, "docker")); err == nil {
		return "", "", fmt.Errorf("Docker context %q uses TLS certificates, which this tool doesn't support; set DOCKER_HOST, DOCKER_TLS_VERIFY and DOCKER_CERT_PATH instead", name)
	}
	return host, source, nil
}

// checkSupportedHost rejects daemon addresses the Docker client library
// can't use. Without this, an ssh:// host fails later with a misleading DNS
// error ("lookup user@host: no such host").
func checkSupportedHost(host, source string) error {
	if strings.HasPrefix(host, "ssh://") {
		return fmt.Errorf("Docker host %s (from %s) uses SSH, which this tool doesn't support; "+
			"forward the remote socket instead, e.g. ssh -NL /tmp/docker.sock:/var/run/docker.sock user@host, "+
			"then set DOCKER_HOST=unix:///tmp/docker.sock", host, source)
	}
	return nil
}
