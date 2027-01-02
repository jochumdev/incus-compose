package shared

import (
	"bytes"
	"log/slog"
	"math"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLogRuntime(t *testing.T) {
	memLimit := debug.SetMemoryLimit(64 << 20)
	gcPercent := debug.SetGCPercent(50)
	t.Cleanup(func() {
		debug.SetMemoryLimit(memLimit)
		debug.SetGCPercent(gcPercent)
	})

	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))

	LogRuntime(logger)
	require.Contains(t, out.String(), "gomemlimit=67108864B gogc=50")

	out.Reset()
	debug.SetMemoryLimit(math.MaxInt64)
	debug.SetGCPercent(-1)

	LogRuntime(logger)
	require.Contains(t, out.String(), "gomemlimit=off gogc=off")

	out.Reset()
	LogRuntime(slog.New(slog.NewTextHandler(&out, nil)))
	require.Empty(t, out.String())
}
