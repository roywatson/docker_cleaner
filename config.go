package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"go.yaml.in/yaml/v3"
)

// CleanRoot is the clean.yml config: the targets to stop and remove.
type CleanRoot struct {
	Containers []string `yaml:"containers"`
	Images     []string `yaml:"images"`
	Volumes    []string `yaml:"volumes"`

	// RemoveContainerImages also removes the image each targeted container
	// was created from (all its tags), even if no images: target matches it.
	// Off by default: that image may be a shared base image such as postgres.
	RemoveContainerImages bool `yaml:"remove_container_images"`
}

// loadConfig reads and validates the config at configPath. Unknown keys
// (e.g. a "container:" typo) are errors rather than silently ignored.
func loadConfig(configPath string) (CleanRoot, error) {
	f, err := os.Open(configPath)
	if err != nil {
		return CleanRoot{}, err
	}
	defer f.Close()
	return parseConfig(configPath, f)
}

func parseConfig(name string, r io.Reader) (CleanRoot, error) {
	var root CleanRoot
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	if err := dec.Decode(&root); err != nil && !errors.Is(err, io.EOF) {
		return CleanRoot{}, fmt.Errorf("%s: %w", name, err)
	}
	// A second "---" document would otherwise be silently ignored.
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return CleanRoot{}, fmt.Errorf("%s: only one YAML document is supported; remove the extra \"---\" section", name)
	}
	// Docker names and tags never have surrounding spaces, so " jobotapi"
	// would never match: trim instead of silently matching nothing.
	// The same goes inside a label target: "label: app = x" means "label:app=x".
	for _, targets := range [][]string{root.Containers, root.Images, root.Volumes} {
		for i := range targets {
			targets[i] = strings.TrimSpace(targets[i])
			if key, value, isLabel := parseLabelTarget(targets[i]); isLabel && strings.Contains(targets[i], "=") {
				targets[i] = labelPrefix + strings.TrimSpace(key) + "=" + strings.TrimSpace(value)
			}
		}
	}
	for _, t := range []struct {
		kind    string
		targets []string
	}{
		{"containers", root.Containers},
		{"images", root.Images},
		{"volumes", root.Volumes},
	} {
		if err := validateTargets(t.kind, t.targets); err != nil {
			return CleanRoot{}, fmt.Errorf("%s: %w", name, err)
		}
	}
	return root, nil
}

// validateTargets rejects empty targets, malformed glob patterns and
// malformed "label:KEY=VALUE" targets (which are only allowed under images).
func validateTargets(kind string, targets []string) error {
	for i, target := range targets {
		if strings.TrimSpace(target) == "" {
			return fmt.Errorf("%s[%d] is empty", kind, i)
		}
		pattern := target
		if key, value, isLabel := parseLabelTarget(target); isLabel {
			if kind != "images" {
				return fmt.Errorf("%s[%d] %q: label: targets are only supported under images", kind, i, target)
			}
			if !strings.Contains(target, "=") || strings.TrimSpace(key) == "" || value == "" {
				return fmt.Errorf("%s[%d] %q: a label target must look like label:KEY=VALUE", kind, i, target)
			}
			pattern = value
		}
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("%s[%d] %q is not a valid pattern: %w", kind, i, target, err)
		}
	}
	return nil
}
