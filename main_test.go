package main

import (
	"errors"
	"strings"
	"testing"
)

func TestConfirm(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		interactive bool
		yes         bool
		want        bool
		wantErr     error
		wantPrompt  bool
	}{
		{name: "-yes skips the prompt", yes: true, want: true},
		{name: "-yes works without a terminal", yes: true, interactive: false, want: true},
		{name: "no terminal and no -yes refuses", interactive: false, wantErr: errNeedsConfirmation},
		{name: "y", input: "y\n", interactive: true, want: true, wantPrompt: true},
		{name: "YES with spaces", input: "  YES \n", interactive: true, want: true, wantPrompt: true},
		{name: "n", input: "n\n", interactive: true, wantPrompt: true},
		{name: "empty answer defaults to no", input: "\n", interactive: true, wantPrompt: true},
		{name: "other text is no", input: "yep\n", interactive: true, wantPrompt: true},
		{name: "EOF without newline", input: "y", interactive: true, want: true, wantPrompt: true},
		{name: "EOF with no input is no", input: "", interactive: true, wantPrompt: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			got, err := confirm(strings.NewReader(tt.input), &out, tt.interactive, tt.yes)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
			if prompted := strings.Contains(out.String(), "[y/N]"); prompted != tt.wantPrompt {
				t.Errorf("prompted = %v, want %v (output %q)", prompted, tt.wantPrompt, out.String())
			}
		})
	}
}

func TestResolveConfigPath(t *testing.T) {
	tests := []struct {
		name       string
		configFlag string
		flagSet    bool
		args       []string
		want       string
		wantErr    string
	}{
		{name: "default", configFlag: "clean.yml", want: "clean.yml"},
		{name: "-config flag", configFlag: "other.yml", flagSet: true, want: "other.yml"},
		{name: "config as argument", configFlag: "clean.yml", args: []string{"other.yml"}, want: "other.yml"},
		{
			name: "flag after the config file", configFlag: "clean.yml",
			args: []string{"other.yml", "-dry-run"}, wantErr: "flag -dry-run comes after the config file",
		},
		{
			name: "-yes after the config file", configFlag: "clean.yml",
			args: []string{"other.yml", "-yes"}, wantErr: "flag -yes comes after the config file",
		},
		{name: "two config files", configFlag: "clean.yml", args: []string{"a.yml", "b.yml"}, wantErr: "too many arguments"},
		{
			name: "-config and an argument", configFlag: "a.yml", flagSet: true,
			args: []string{"b.yml"}, wantErr: "config file given twice",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveConfigPath(tt.configFlag, tt.flagSet, tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
