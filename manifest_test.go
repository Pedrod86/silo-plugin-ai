package main

import (
	"testing"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

func TestManifestValid(t *testing.T) {
	m, err := manifest.Load(manifestJSON)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := manifest.Validate(m); err != nil {
		t.Fatalf("validate: %v", err)
	}
}
