package config

import (
	"path/filepath"
	"testing"
)

func TestKubernetesDeploymentProfilesLoadWithoutOptionalLLMToken(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://nerv:nerv@localhost:5432/nerv?sslmode=disable")
	clearLLMConnectionEnv(t)
	t.Setenv("NERV_GOTIFY_TOKEN", "")

	profiles := []struct {
		name string
		path string
	}{
		{name: "base", path: filepath.Join("..", "..", "deploy", "base", "config.yaml")},
		{name: "local", path: filepath.Join("..", "..", "deploy", "local", "config.yaml")},
		{name: "homelab-test", path: filepath.Join("..", "..", "deploy", "homelab-test", "config.yaml")},
		{name: "example", path: filepath.Join("..", "..", "config.example.yaml")},
	}
	for _, profile := range profiles {
		t.Run(profile.name, func(t *testing.T) {
			if profile.name == "example" {
				t.Setenv("NERV_GOTIFY_TOKEN", "test-gotify-token")
			}
			path := profile.path
			cfg, err := LoadFile(path)
			if err != nil {
				t.Fatalf("LoadFile(%q): %v", path, err)
			}
			if cfg.LLMToken != "" {
				t.Fatalf("optional LLM token unexpectedly set")
			}
		})
	}
}
