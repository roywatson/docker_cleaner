package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseConfig(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		want    CleanRoot
		wantErr string
	}{
		{
			name: "valid",
			yaml: "containers: [jobotapi]\nimages: [\"jobot*\"]\nvolumes: [jobot-db]\n",
			want: CleanRoot{Containers: []string{"jobotapi"}, Images: []string{"jobot*"}, Volumes: []string{"jobot-db"}},
		},
		{name: "empty file is an empty config", yaml: ""},
		{
			name: "remove_container_images opt-in",
			yaml: "containers: [jobotapi]\nremove_container_images: true\n",
			want: CleanRoot{Containers: []string{"jobotapi"}, RemoveContainerImages: true},
		},
		{name: "null list item is dropped", yaml: "containers:\n  - jobotapi\n  -\n", want: CleanRoot{Containers: []string{"jobotapi"}}},
		{name: "unknown key", yaml: "container: [jobotapi]\n", wantErr: "field container not found"},
		{name: "empty target", yaml: "images: [\"\"]\n", wantErr: "images[0] is empty"},
		{name: "blank target", yaml: "volumes: [\"  \"]\n", wantErr: "volumes[0] is empty"},
		{name: "bad pattern", yaml: "containers: [\"jobot[\"]\n", wantErr: "not a valid pattern"},
		{
			name: "label target under images",
			yaml: "images: [\"label:com.example.project=jobot*\"]\n",
			want: CleanRoot{Images: []string{"label:com.example.project=jobot*"}},
		},
		{name: "label target under containers", yaml: "containers: [\"label:app=x\"]\n", wantErr: "only supported under images"},
		{name: "label target under volumes", yaml: "volumes: [\"label:app=x\"]\n", wantErr: "only supported under images"},
		{name: "label target without =", yaml: "images: [\"label:app\"]\n", wantErr: "label:KEY=VALUE"},
		{name: "label target without key", yaml: "images: [\"label:=x\"]\n", wantErr: "label:KEY=VALUE"},
		{name: "label target without value", yaml: "images: [\"label:app=\"]\n", wantErr: "label:KEY=VALUE"},
		{name: "label target bad value pattern", yaml: "images: [\"label:app=x[\"]\n", wantErr: "not a valid pattern"},
		{
			name: "whitespace around targets is trimmed",
			yaml: "containers: [\" jobotapi \"]\nimages: [\"label:app=x \"]\nvolumes: [\"\\tjobot-db\"]\n",
			want: CleanRoot{Containers: []string{"jobotapi"}, Images: []string{"label:app=x"}, Volumes: []string{"jobot-db"}},
		},
		{
			name: "spaces inside a label target are trimmed",
			yaml: "images: [\"label: app = jobot* \", \"label:a b=c d\"]\n",
			want: CleanRoot{Images: []string{"label:app=jobot*", "label:a b=c d"}},
		},
		{name: "two YAML documents", yaml: "containers: [a]\n---\nvolumes: [b]\n", wantErr: "only one YAML document"},
		{name: "second document of the wrong shape", yaml: "containers: [a]\n---\n- b\n", wantErr: "only one YAML document"},
		{name: "leading document marker is fine", yaml: "---\ncontainers: [a]\n", want: CleanRoot{Containers: []string{"a"}}},
		{name: "trailing end-of-document marker is fine", yaml: "containers: [a]\n...\n", want: CleanRoot{Containers: []string{"a"}}},
		{name: "malformed yaml", yaml: "containers: [\n", wantErr: "test.yml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseConfig("test.yml", strings.NewReader(tt.yaml))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	if _, err := loadConfig(filepath.Join(t.TempDir(), "missing.yml")); err == nil {
		t.Error("expected error for missing file")
	}

	p := filepath.Join(t.TempDir(), "clean.yml")
	if err := os.WriteFile(p, []byte("volumes: [jobot-db]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadConfig(p)
	if err != nil || !reflect.DeepEqual(got.Volumes, []string{"jobot-db"}) {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestExampleConfigParses(t *testing.T) {
	if _, err := loadConfig("example.clean.yml"); err != nil {
		t.Fatal(err)
	}
}
