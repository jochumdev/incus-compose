package shared

import (
	"log/slog"
	"math"
	"runtime"
	"runtime/metrics"
	"strconv"
)

// LogRuntime logs the Go runtime's effective settings at debug level.
func LogRuntime(logger *slog.Logger) {
	// runtime/metrics because runtime/debug can only read GOGC by setting it.
	samples := []metrics.Sample{
		{Name: "/gc/gomemlimit:bytes"},
		{Name: "/gc/gogc:percent"},
	}
	metrics.Read(samples)

	memLimit := "off"
	if samples[0].Value.Uint64() != math.MaxInt64 {
		memLimit = strconv.FormatUint(samples[0].Value.Uint64(), 10) + "B"
	}

	gcPercent := "off"
	if samples[1].Value.Uint64() != math.MaxUint64 {
		gcPercent = strconv.FormatUint(samples[1].Value.Uint64(), 10)
	}

	logger.Debug("runtime",
		"goversion", runtime.Version(),
		"platform", runtime.GOOS+"/"+runtime.GOARCH,
		"numcpu", runtime.NumCPU(),
		"gomaxprocs", runtime.GOMAXPROCS(0),
		"gomemlimit", memLimit,
		"gogc", gcPercent,
	)
}
