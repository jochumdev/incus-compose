package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/internal/testlib"
)

// TestE2EDependencyTimeout pins that waiting for a dependency does not count
// against --timeout: each service is healthy in time, the chain takes longer.
func TestE2EDependencyTimeout(t *testing.T) {
	t.Parallel()
	testlib.SkipE2E(t)

	dir := testlib.WriteTempFiles(t, map[string]string{
		"compose.yaml": `x-service: &service
  image: docker.io/alpine:latest
  entrypoint: ["sh", "-c", "sleep 12; touch /tmp/ok; exec sh"]
  healthcheck:
    test: ["CMD", "test", "-f", "/tmp/ok"]
    interval: 1s
    retries: 60
services:
  first:
    <<: *service
  second:
    <<: *service
    depends_on:
      first: {condition: service_healthy}
  third:
    <<: *service
    depends_on:
      second: {condition: service_healthy}
`,
	})
	compose := filepath.Join(dir, "compose.yaml")
	testlib.CleanupCompose(t, t.Name(), "-f", compose, "down", "--volumes", "--project")

	_, err := testlib.RunCompose(t.Context(), t, t.Name(), "", nil, "-f", compose, "up", "-d", "--timeout", "22s", "--dependency-timeout", "0")
	require.NoError(t, err)
}
