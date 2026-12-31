package migrations_test

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// Store tests migrate from the filesystem; the cluster uses an explicit
// ConfigMap file list. Check that deployment ships the same schema we test.
func TestDeploymentIncludesEveryMigration(t *testing.T) {
	root := filepath.Join("..", "..", "local")
	manifest, err := os.ReadFile(filepath.Join(root, "manifests", "platform", "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Generators []struct {
			Name  string   `yaml:"name"`
			Files []string `yaml:"files"`
		} `yaml:"configMapGenerator"`
	}
	if err = yaml.Unmarshal(manifest, &config); err != nil {
		t.Fatal(err)
	}
	shipped := map[string]bool{}
	for _, generator := range config.Generators {
		if generator.Name == "migrations" {
			for _, path := range generator.Files {
				shipped[filepath.Base(path)] = true
			}
		}
	}
	files, err := filepath.Glob(filepath.Join(root, "migrations", "*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no migration files found")
	}
	for _, path := range files {
		if !shipped[filepath.Base(path)] {
			t.Errorf("migration %s is tested from disk but missing from deployment ConfigMap", filepath.Base(path))
		}
	}
}
