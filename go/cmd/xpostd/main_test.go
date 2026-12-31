package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"xpost/internal/app"
)

func TestProcessStartupLogCarriesDeploymentIdentity(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	logger = withRuntimeIdentity(logger, app.Config{
		Build: "go-build", SourceCommit: strings.Repeat("a", 40), DeployRunID: "release-run-7",
	}, 1234, "go-test")
	logger.Info("HTTP listening", "event", "process.bind.finish", "outcome", "listening")
	for _, want := range []string{`"build":"go-build"`, `"source_commit":"` + strings.Repeat("a", 40) + `"`,
		`"run_id":"release-run-7"`, `"instance_id":1234`, `"event":"process.bind.finish"`} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("startup record missing %s: %s", want, output.String())
		}
	}
}
