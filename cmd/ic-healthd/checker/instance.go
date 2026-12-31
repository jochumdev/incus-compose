package checker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"time"

	"github.com/avast/retry-go/v5"

	"github.com/lxc/incus/v7/shared/util"

	"github.com/lxc/incus-compose/iclient"
	"github.com/lxc/incus-compose/ievent/iutil"
	"github.com/lxc/incus-compose/shared"

	incusApi "github.com/lxc/incus/v7/shared/api"
)

// retryBusy runs write again while Incus rejects it for the instance's
// operation lock. The lock is taken by the driver, so a caller that creates an
// operation must do its wait inside write.
func retryBusy(ctx context.Context, conn *iclient.Connection, project string, name string, write func() error) error {
	return retry.New(
		retry.Context(ctx),
		retry.Attempts(6),
		retry.Delay(250*time.Millisecond),
		retry.LastErrorOnly(true),
		retry.RetryIf(func(err error) bool {
			return errors.Is(err, iclient.ErrInstanceBusy)
		}),
	).Do(func() error {
		err := write()
		if !errors.Is(err, iclient.ErrInstanceBusy) {
			return err
		}

		// Start the next attempt when the instance is free rather than on a
		// fixed delay that may well land while the lock is still held.
		waitErr := conn.WaitInstanceBusy(ctx, project, name)
		if waitErr != nil {
			return waitErr
		}

		return err
	})
}

func patchInstanceConfig(ctx context.Context, logger *slog.Logger, conn *iclient.Connection, project string, instance string, config map[string]string) error {
	// Bounded because this runs on the Run loop.
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()

	logger.Log(ctx, shared.LevelTrace, "Updating an instances config", "instance", instance, "patch", config)

	return retryBusy(ctx, conn, project, instance, func() error {
		return conn.PatchInstanceConfig(ctx, project, instance, config)
	})
}

// WriteStatus writes one health status value onto one instance.
func WriteStatus(ctx context.Context, logger *slog.Logger, conn *iclient.Connection, project string, instance string, status string) error {
	return patchInstanceConfig(ctx, logger, conn, project, instance, map[string]string{shared.HealthStatusKey: status})
}

type instanceConfig struct {
	test          []string
	startPeriod   time.Duration
	startInterval time.Duration
	interval      time.Duration
	timeout       time.Duration
	retries       int

	// The image's own process, from oci.cwd/oci.uid/oci.gid. A check is
	// written for that process and an exec is none of it by default.
	cwd string
	uid uint32
	gid uint32

	restart string

	running bool
}

// command is what to run in an instance, and as what.
type command struct {
	cmd []string
	cwd string
	uid uint32
	gid uint32
}

func (ic *instanceConfig) equals(other *instanceConfig) bool {
	return slices.Equal(ic.test, other.test) &&
		ic.startPeriod == other.startPeriod &&
		ic.startInterval == other.startInterval &&
		ic.interval == other.interval &&
		ic.timeout == other.timeout &&
		ic.retries == other.retries &&
		ic.cwd == other.cwd &&
		ic.uid == other.uid &&
		ic.gid == other.gid &&
		ic.restart == other.restart &&
		ic.running == other.running
}

type instanceResult struct {
	kind    instanceResultKind
	name    string
	project string

	// ctx identifies the action that ran: an abandoned one can still deliver,
	// and the loop compares this against the context it holds.
	ctx context.Context

	config *instanceConfig

	// status is the value that was written, for instanceResultStatus.
	status string

	// duration is how long the check exec took, for instanceResultChecked.
	duration time.Duration

	// moot says a restart found the instance running again and left it alone;
	// the fold treats the outcome as a start, not a restart.
	moot bool

	err error
}

func (r instanceResult) Key() string {
	return r.project + "/" + r.name
}

type instance struct {
	name    string
	project string
	config  *instanceConfig

	state instanceState

	due    time.Time
	action instanceAction

	// onlyIfStopped marks a restart queued because the instance was down: at
	// fire time a running instance means someone else started it, and the
	// restart is moot rather than a reason to force-stop it.
	onlyIfStopped bool

	// actionContext is created fresh per action and cleared the moment one
	// ends, so its identity says which action a result came from.
	actionDeadline time.Time
	actionContext  context.Context
	actionCancel   context.CancelFunc

	inRestart   bool
	restartDone time.Time

	// failures counts consecutive failed checks since the last success.
	// Failures inside the start period do not count, as in docker.
	failures int

	// status is the last value known to be on the instance, so a write only
	// happens on a transition. Discovery refreshes it.
	status string

	// restartDelay doubles per restart; a healthy check rebases it.
	restartDelay time.Duration
}

// instanceStarted puts an instance in the shape a fresh start leaves it in: due
// for a check at once, its failure run cleared and its start period re-armed.
func instanceStarted(inst *instance, now time.Time) {
	inst.config.running = true
	inst.state = instanceIdle
	inst.action = instanceActionCheck
	inst.failures = 0
	inst.due = now

	// As in docker, a restarted instance gets its start period back.
	inst.inRestart = inst.config.startPeriod > 0
	if inst.inRestart {
		inst.restartDone = now.Add(inst.config.startPeriod)
	}
}

// baseRestartDelay is interval*retries, clamped to [defaultRestartDelay, maxRestartDelay].
func baseRestartDelay(cfg *instanceConfig) time.Duration {
	if cfg.interval <= 0 || cfg.retries <= 0 {
		return defaultRestartDelay
	}

	return max(min(cfg.interval*time.Duration(cfg.retries), maxRestartDelay), defaultRestartDelay)
}

func getInstance(ctx context.Context, conn *iclient.Connection, project string, name string) (*incusApi.Instance, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()

	inst, _, err := conn.GetInstance(ctx, project, name, nil)
	if err != nil {
		return nil, err
	}

	return &inst.Instance, nil
}

func parseInstanceConfig(config map[string]string, running bool) (*instanceConfig, error) {
	wantsChecking := config[shared.HealthKeyPrefix+"test"] != "" ||
		slices.Contains(shared.RestartPolicies, config[shared.HealthKeyPrefix+"restart"])

	// Watching is opt-in. One that looks like it wants checking but never
	// opted in is reported rather than assumed.
	if !util.IsTrue(config[shared.HealthEnabledKey]) {
		if wantsChecking {
			return nil, ErrInstanceNotEnabled
		}

		return nil, ErrInstanceNoHealthcheck
	}

	if !wantsChecking {
		return nil, ErrInstanceNoHealthcheck
	}

	cfg := instanceConfig{
		startPeriod:   defaultRestartPeriod,
		startInterval: defaultRestartInterval,
		interval:      defaultInterval,
		timeout:       defaultTimeout,
		retries:       defaultRetries,
		cwd:           config["oci.cwd"],
		restart:       config[shared.HealthKeyPrefix+"restart"],
		running:       running,
	}

	// Absent parses to 0, which is root, which is where an exec landed anyway.
	uid, err := strconv.ParseUint(config["oci.uid"], 10, 32)
	if err == nil {
		cfg.uid = uint32(uid)
	}

	gid, err := strconv.ParseUint(config["oci.gid"], 10, 32)
	if err == nil {
		cfg.gid = uint32(gid)
	}

	testRaw := config[shared.HealthKeyPrefix+"test"]
	if testRaw == "" && slices.Contains(shared.RestartPolicies, cfg.restart) {
		// Restart policy without a test: probe with a no-op so run state is watched.
		testRaw = `["NONE"]`
	}

	if testRaw != "" {
		if err := json.Unmarshal([]byte(testRaw), &cfg.test); err != nil {
			return nil, fmt.Errorf("parsing test: %w", err)
		}
	}

	if len(cfg.test) > 0 && cfg.test[0] == "CMD-SHELL" && len(cfg.test) < 2 {
		return nil, errors.New("CMD-SHELL requires a command")
	}

	v := config[shared.HealthKeyPrefix+"start_period"]
	if v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("parsing start_period: %w", err)
		}
		cfg.startPeriod = d
	}

	v = config[shared.HealthKeyPrefix+"start_interval"]
	if v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("parsing start_interval: %w", err)
		}
		if d <= 0 {
			return nil, errors.New("start_interval must be greater than 0")
		}
		cfg.startInterval = d
	}

	v = config[shared.HealthKeyPrefix+"interval"]
	if v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("parsing interval: %w", err)
		}
		if d <= 0 {
			return nil, errors.New("interval must be greater than 0")
		}
		cfg.interval = d
	}

	v = config[shared.HealthKeyPrefix+"timeout"]
	if v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("parsing timeout: %w", err)
		}
		if d <= 0 {
			return nil, errors.New("timeout must be greater than 0")
		}
		cfg.timeout = d
	}

	v = config[shared.HealthKeyPrefix+"retries"]
	if v != "" {
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("parsing retries: %w", err)
		}
		if n == 0 {
			return nil, errors.New("retries must be greater than 0")
		}
		cfg.retries = int(n)
	}

	return &cfg, nil
}

// instKey is how an instance is held: by project and name, never by name
// alone. A delete is never enriched, so the key cannot ask for a read.
func instKey(ev *iutil.Event) string {
	return ev.ProjectName() + "/" + ev.Name()
}

// saveInstance folds one enriched event into what is held, leaving a new
// instance the way a discovery does: idle, due for a check at once.
func saveInstance(instances map[string]*instance, ev *iutil.Event) (*instance, error) {
	if !ev.Enriched(iutil.EnrichedInstance) {
		return nil, errors.New("event without an instance read")
	}

	k := instKey(ev)
	evInst := ev.Instance()

	instConfig, err := parseInstanceConfig(maps.Collect(evInst.Config()), evInst.Running())
	if err != nil {
		delete(instances, k)
		return nil, err
	}

	inst, ok := instances[k]
	if !ok {
		now := time.Now()

		inst = &instance{
			name:         ev.Name(),
			project:      ev.ProjectName(),
			state:        instanceIdle,
			action:       instanceActionCheck,
			due:          now,
			restartDelay: baseRestartDelay(instConfig),
		}

		if !instConfig.running {
			inst.state = instanceParked
			inst.action = ""
		} else if instConfig.startPeriod > 0 {
			inst.inRestart = true
			inst.restartDone = now.Add(instConfig.startPeriod)
		}

		instances[k] = inst
	} else if !instConfig.running && inst.action == instanceActionCheck {
		inst.state = instanceParked
		inst.action = ""
	} else if instConfig.running && inst.state == instanceParked {
		instanceStarted(inst, time.Now())
	}

	s, ok := evInst.ConfigValue(shared.HealthStatusKey)
	if ok {
		inst.status = s
	} else {
		inst.status = shared.HealthStatusUnknown
	}

	inst.config = instConfig

	return inst, nil
}

// logNotWatched says why an event left its instance unwatched.
func logNotWatched(logger *slog.Logger, name string, err error) {
	switch {
	case errors.Is(err, ErrInstanceNotEnabled):
		// The one case worth saying out loud: it asked to be
		// checked and will not be.
		logger.Warn("Not watching an instance that has a healthcheck but is not enabled",
			"instance", name, "key", shared.HealthEnabledKey)
	case errors.Is(err, ErrInstanceNoHealthcheck):
		// Nothing to say: these are the normal reasons to skip.
	default:
		logger.Error("Discover failed", "instance", name, "error", err)
	}
}

// handleInstanceEvent does what the name says, all operations MUST be non-blocking.
// goroutines are not allowed to modify instances or its values.
func handleInstanceEvent(ctx context.Context, logger *slog.Logger, conn *iclient.Connection, instances map[string]*instance, results chan instanceResult, ev *iutil.Event) {
	// Everything below keys on the name; an action carrying none would fold
	// into an entry called "".
	if ev.Name() == "" {
		return
	}

	switch ev.Action() {
	case incusApi.EventLifecycleInstanceStarted, incusApi.EventLifecycleInstanceRestarted, incusApi.EventLifecycleInstanceResumed:
		inst, err := saveInstance(instances, ev)
		if err != nil {
			logNotWatched(logger, ev.Name(), err)
			return
		}

		// An action in flight owns the instance; its result says what comes next.
		if inst.state == instanceChecking || inst.state == instanceRestarting {
			return
		}

		// It is running again, whoever did it, so a queued restart is moot.
		instanceStarted(inst, time.Now())

	case incusApi.EventLifecycleInstanceStopped, incusApi.EventLifecycleInstanceShutdown:
		// An action in flight owns the instance; its result says what comes
		// next. Before saveInstance: its fold would park a not-running one,
		// clobbering the in-flight state.
		if held, ok := instances[instKey(ev)]; ok &&
			(held.state == instanceChecking || held.state == instanceRestarting) {
			return
		}

		inst, err := saveInstance(instances, ev)
		if err != nil {
			logNotWatched(logger, ev.Name(), err)
			return
		}

		// Before the branches below, one of which stops watching it entirely.
		reportStatus(ctx, logger, conn, ev.ProjectName(), results, inst, shared.HealthStatusStopped)

		// Before anything else, so a policy dropped since discovery still drops
		// the instance rather than scheduling a restart for it.
		if !slices.Contains(shared.RestartPolicies, inst.config.restart) {
			if inst.actionCancel != nil {
				inst.actionCancel()
			}

			delete(instances, instKey(ev))

			return
		}

		// Already waiting on a restart: leave its backoff alone.
		if inst.action == instanceActionRestart {
			return
		}

		// A stop nobody asked for, so widen the window: a crash loop backs off.
		inst.state = instanceIdle
		inst.action = instanceActionRestart
		inst.onlyIfStopped = true
		inst.due = time.Now().Add(inst.restartDelay)
		inst.restartDelay = min(inst.restartDelay*2, maxRestartDelay)

	case incusApi.EventLifecycleInstanceUpdated:
		inst, err := saveInstance(instances, ev)
		if err != nil {
			logNotWatched(logger, ev.Name(), err)
			return
		}

		// A stopped instance has no verdict to earn until it runs again, and a
		// sweep's trickle is the first one to say so.
		if !inst.config.running {
			reportStatus(ctx, logger, conn, ev.ProjectName(), results, inst, shared.HealthStatusStopped)
		}
	case incusApi.EventLifecycleInstanceDeleted:
		k := instKey(ev)

		inst, ok := instances[k]
		if ok && inst.actionCancel != nil {
			inst.actionCancel()
		}

		delete(instances, k)
	default:
		// The chain walks more than this plugin asked for; everything else
		// passes without a fold.
	}
}

// instanceRestartAction starts an instance unless it was stopped on purpose,
// and reports the outcome. With onlyIfStopped a running instance is left
// alone: the restart was queued for a down one and is moot.
func instanceRestartAction(ctx context.Context, conn *iclient.Connection, project string, name string, onlyIfStopped bool) instanceResult {
	res := instanceResult{kind: instanceResultRestarted, name: name, project: project}

	inst, err := getInstance(ctx, conn, project, name)
	switch {
	case err != nil:
		res.err = err
		return res
	case util.IsTrue(inst.Config[shared.HealthStoppedKey]):
		res.err = ErrIntentionallyStopped
		return res
	default:
		state, _, err := conn.GetInstanceState(ctx, project, name)
		if err != nil {
			res.err = err
			return res
		}

		if state.StatusCode != incusApi.Stopped {
			if onlyIfStopped && state.StatusCode == incusApi.Running {
				// Someone else started it; force-stopping it would undo that.
				res.moot = true
				return res
			}

			stopReq := incusApi.InstanceStatePut{
				Action:  "stop",
				Timeout: -1,
				Force:   true,
			}

			err := setInstanceState(ctx, conn, project, name, stopReq)
			if err != nil {
				res.err = err
				return res
			}
		}
	}

	res.err = setInstanceState(ctx, conn, project, name, incusApi.InstanceStatePut{
		Action:  "start",
		Timeout: -1,
	})

	return res
}

// setInstanceState runs a state change to its end. The wait is inside the
// retry because Incus reports the instance's operation lock on the operation,
// not on the request that started it.
func setInstanceState(ctx context.Context, conn *iclient.Connection, project string, name string, state incusApi.InstanceStatePut) error {
	return retryBusy(ctx, conn, project, name, func() error {
		op, err := conn.UpdateInstanceState(ctx, project, name, state, "")
		if err != nil {
			return err
		}

		_, err = iclient.WaitOperation(ctx, op)

		return err
	})
}

func instanceExec(ctx context.Context, logger *slog.Logger, conn *iclient.Connection, project string, name string, run command) (int, string, string, error) {
	var stdout, stderr bytes.Buffer

	post := incusApi.InstanceExecPost{Command: run.cmd, Cwd: run.cwd, User: run.uid, Group: run.gid}

	updates, err := conn.ExecInstance(ctx, project, name, post, &iclient.InstanceExecArgs{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		return -1, "", "", err
	}

	// The channel closes once the output has drained too, so by here the
	// buffers hold everything the command wrote.
	op, err := iclient.WaitOperation(ctx, updates)
	if err != nil {
		cancelExec(ctx, logger, conn, project, name, op)

		return -1, stdout.String(), stderr.String(), err
	}

	exitCode, ok := op.Metadata["return"].(float64)
	if !ok {
		return -1, "", "", nil
	}

	return int(exitCode), stdout.String(), stderr.String(), nil
}

// cancelExec asks the server to reap an exec the checker gave up on, so the
// command does not keep running in the instance after its probe timed out.
func cancelExec(ctx context.Context, logger *slog.Logger, conn *iclient.Connection, project string, name string, op incusApi.Operation) {
	if op.ID == "" || ctx.Err() == nil {
		return
	}

	// ctx is already done, so the cancel needs a budget of its own.
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), apiTimeout)
	defer cancel()

	err := conn.CancelOperation(cancelCtx, project, op)
	if err != nil {
		logger.Debug("Canceling exec operation", "instance", name, "error", err)
	}
}

func instanceCheckAction(ctx context.Context, logger *slog.Logger, conn *iclient.Connection, project string, name string, cfg *instanceConfig) instanceResult {
	res := instanceResult{kind: instanceResultChecked, name: name, project: project}

	inst, _, err := conn.GetInstanceState(ctx, project, name)
	if err != nil {
		logger.Debug("Fetching instance status error", "instance", name, "error", err)

		res.err = err
		return res
	}

	if inst.StatusCode != incusApi.Running {
		logger.Log(ctx, shared.LevelTrace, "Instance is not running", "instance", name, "status", inst.Status)

		res.err = ErrNotRunning
		return res
	}

	if len(cfg.test) == 0 {
		res.err = errors.New("trying to run a check on a instance without a test")
		return res
	}

	run := command{cwd: cfg.cwd, uid: cfg.uid, gid: cfg.gid}
	switch cfg.test[0] {
	case "CMD":
		run.cmd = cfg.test[1:]
	case "CMD-SHELL":
		run.cmd = []string{"/bin/sh", "-c", cfg.test[1]}
	case "NONE":
		return res
	default:
		// Assume it's a direct command
		run.cmd = cfg.test
	}

	start := time.Now()
	exitCode, stdout, stderr, err := instanceExec(ctx, logger, conn, project, name, run)
	res.duration = time.Since(start)
	if err != nil {
		logger.Debug("exec error", "error", err, "stdout", stdout, "stderr", stderr)
		res.err = err
		return res
	}

	if exitCode != 0 {
		res.err = fmt.Errorf("cmd failed, exit code: %d", exitCode)
	}

	return res
}

// instanceStatusAction writes user.healthcheck.status, the only key the daemon
// owns on a watched instance.
func instanceStatusAction(ctx context.Context, logger *slog.Logger, conn *iclient.Connection, project string, name, status string) instanceResult {
	res := instanceResult{kind: instanceResultStatus, name: name, project: project, status: status}
	res.err = patchInstanceConfig(ctx, logger, conn, project, name, map[string]string{shared.HealthStatusKey: status})

	return res
}

// reportStatus writes status when it differs from what the instance last had,
// so a write only happens on a transition.
func reportStatus(ctx context.Context, logger *slog.Logger, conn *iclient.Connection, project string, results chan<- instanceResult, inst *instance, status string) {
	if status == inst.status {
		return
	}

	// Recorded before the write lands, so two writes in flight cannot invert.
	inst.status = status

	go func(name string) {
		res := instanceStatusAction(ctx, logger, conn, project, name, status)

		select {
		case <-ctx.Done():
		case results <- res:
		}
	}(inst.name)
}

// checkFailed applies one failed check and returns the status to report. The
// watchdog goes through here too: as in docker, a timed-out probe is a failure.
func checkFailed(inst *instance, now time.Time) string {
	if inst.inRestart {
		// As in docker, failures inside the start period are not counted.
		return shared.HealthStatusStarting
	}

	inst.failures++

	if inst.failures < inst.config.retries {
		return inst.status
	}

	// Retries exhausted: hand it to the restart policy and count afresh. The
	// escalation cycles the instance whether it is up or down.
	if slices.Contains(shared.RestartPolicies, inst.config.restart) {
		inst.failures = 0
		inst.action = instanceActionRestart
		inst.onlyIfStopped = false
		inst.due = now.Add(inst.restartDelay)
		inst.restartDelay = min(inst.restartDelay*2, maxRestartDelay)
	}

	return shared.HealthStatusUnhealthy
}

func runInstanceActions(ctx context.Context, logger *slog.Logger, conn *iclient.Connection, pool pools, instances map[string]*instance, resultChan chan<- instanceResult, metrics bool) time.Time {
	var earliest time.Time
	now := time.Now()

	keep := func(due time.Time) {
		if earliest.IsZero() || due.Before(earliest) {
			earliest = due
		}
	}

	// defer reschedules an action no worker was free for.
	deferAction := func(inst *instance) {
		logger.Debug("Deferring an action, every worker is busy", "project", inst.project, "instance", inst.name, "action", inst.action)

		inst.due = now.Add(poolRetryDelay + rand.N(poolRetryDelay)) // nolint:gosec
		keep(inst.due)
	}

	for _, inst := range instances {
		if inst.state != instanceIdle {
			if !inst.actionDeadline.IsZero() && now.After(inst.actionDeadline) {
				logger.Warn("Action deadline exceeded", "project", inst.project, "instance", inst.name, "state", inst.state)
				// Clearing the context marks what the abandoned action reports as stale.
				inst.actionCancel()

				checking := inst.state == instanceChecking

				inst.state = instanceIdle
				inst.actionContext = nil
				inst.actionCancel = nil
				inst.actionDeadline = time.Time{}

				if checking {
					// As in docker, a probe that exceeds its timeout is a
					// failed probe.
					reportStatus(ctx, logger, conn, inst.project, resultChan, inst, checkFailed(inst, now))
					if metrics {
						checksTotal.WithLabelValues("failed").Inc()
						// The exec never reported back, so the timeout is the
						// only duration we have.
						checkDuration.WithLabelValues(inst.project, inst.name).Observe(inst.config.timeout.Seconds())
						lastCheckTimestamp.WithLabelValues(inst.project, inst.name).Set(float64(now.Unix()))
					}

					// checkFailed sets its own deadline when it escalates.
					if inst.action != instanceActionRestart {
						inst.due = now.Add(inst.config.interval)
					}
				} else {
					// A restart that timed out is a restart that failed.
					inst.due = now.Add(inst.restartDelay)
					inst.restartDelay = min(inst.restartDelay*2, maxRestartDelay)
					if metrics {
						restartsTotal.WithLabelValues("failed").Inc()
					}
				}
			}
			continue
		}

		if now.Before(inst.due) {
			keep(inst.due)
			continue
		}

		switch inst.action {
		case instanceActionRestart:
			actionCtx, cancel := context.WithCancel(ctx)
			name, onlyIfStopped := inst.name, inst.onlyIfStopped

			logger.Info("Restarting", "instance", name)
			err := pool.restart.Submit(func() {
				res := instanceRestartAction(actionCtx, conn, inst.project, name, onlyIfStopped)
				res.ctx = actionCtx

				select {
				case <-actionCtx.Done():
				case resultChan <- res:
				}
			})
			if err != nil {
				cancel()
				deferAction(inst)
				if metrics {
					poolRefusals.WithLabelValues("restart").Inc()
				}
				continue
			}

			inst.state = instanceRestarting
			inst.actionDeadline = now.Add(restartTimeout)
			inst.actionContext, inst.actionCancel = actionCtx, cancel
		case instanceActionCheck:
			// No need to check an instance without a test, or one that is not running.
			if len(inst.config.test) == 0 || !inst.config.running {
				continue
			}

			actionCtx, cancel := context.WithCancel(ctx)
			name, cfg := inst.name, inst.config

			err := pool.check.Submit(func() {
				res := instanceCheckAction(actionCtx, logger, conn, inst.project, name, cfg)
				res.ctx = actionCtx

				select {
				case <-actionCtx.Done():
				case resultChan <- res:
				}
			})
			if err != nil {
				cancel()
				deferAction(inst)
				if metrics {
					poolRefusals.WithLabelValues("check").Inc()
				}

				continue
			}

			// Committed only once the action is running: a refused one keeps
			// its idle state, and the watchdog never sees a deadline it never had.
			inst.state = instanceChecking
			inst.actionDeadline = now.Add(inst.config.timeout)
			inst.actionContext, inst.actionCancel = actionCtx, cancel
		}
	}

	return earliest
}

// handleInstanceResult applies one action's outcome. Like handleInstanceEvent it
// must not block: the status write it may start runs on its own goroutine.
func handleInstanceResult(ctx context.Context, logger *slog.Logger, conn *iclient.Connection, instances map[string]*instance, results chan<- instanceResult, res instanceResult, metrics bool) {
	switch res.kind {
	case instanceResultChecked:
		inst, ok := instances[res.Key()]
		if !ok {
			logger.Error("Got check result for an unknown instance", "instance", res.name, "result", res.err)
			return
		}

		if res.ctx != inst.actionContext {
			logger.Debug("Dropping a stale check result", "instance", res.name)
			return
		}

		inst.state = instanceIdle

		// Releasing the context is what unhooks it from evCtx.
		inst.actionCancel()
		inst.actionCancel = nil
		inst.actionContext = nil
		inst.actionDeadline = time.Time{}

		now := time.Now()
		if inst.inRestart && !now.Before(inst.restartDone) {
			inst.inRestart = false
		}

		if res.config != nil && !inst.config.equals(res.config) {
			inst.config = res.config
		}

		// The instance stopped, which is a lifecycle fact and not a health
		// verdict, so it earns no failure. A stop event may never arrive -
		// one already stopped at discovery never had one - so the restart is
		// scheduled here too, and the event path leaves a queued one alone.
		if errors.Is(res.err, ErrNotRunning) {
			inst.config.running = false
			reportStatus(ctx, logger, conn, res.project, results, inst, shared.HealthStatusStopped)

			if slices.Contains(shared.RestartPolicies, inst.config.restart) {
				inst.action = instanceActionRestart
				inst.onlyIfStopped = true
				inst.due = time.Now().Add(inst.restartDelay)
				inst.restartDelay = min(inst.restartDelay*2, maxRestartDelay)
			}

			return
		}

		var want string

		if res.err == nil {
			inst.failures = 0
			want = shared.HealthStatusHealthy

			// Staying up is what earns a fresh restart budget.
			inst.restartDelay = baseRestartDelay(inst.config)

			// As in docker, the first success ends the start period early.
			inst.inRestart = false
			if metrics {
				checksTotal.WithLabelValues("passed").Inc()
				checkDuration.WithLabelValues(inst.project, inst.name).Observe(res.duration.Seconds())
				lastCheckTimestamp.WithLabelValues(inst.project, inst.name).Set(float64(now.Unix()))
			}
		} else {
			logger.Debug("Check failed", "instance", inst.name, "inStart", inst.inRestart,
				"failures", inst.failures, "retries", inst.config.retries, "error", res.err)

			want = checkFailed(inst, now)
			if metrics {
				checksTotal.WithLabelValues("failed").Inc()
				checkDuration.WithLabelValues(inst.project, inst.name).Observe(res.duration.Seconds())
				lastCheckTimestamp.WithLabelValues(inst.project, inst.name).Set(float64(now.Unix()))
			}
		}

		reportStatus(ctx, logger, conn, res.project, results, inst, want)

		// A stop in flight or an escalation already set the deadline it wants.
		if inst.action == instanceActionRestart {
			return
		}

		interval := inst.config.interval
		if inst.inRestart {
			interval = inst.config.startInterval
		}

		inst.due = now.Add(interval + rand.N(interval/4)) // nolint:gosec
	case instanceResultRestarted:
		inst, ok := instances[res.Key()]
		if !ok {
			logger.Error("Got start result for an unknown instance", "instance", res.name, "result", res.err)
			return
		}

		if res.ctx != inst.actionContext {
			logger.Debug("Dropping a stale restart result", "instance", res.name)
			return
		}

		inst.actionCancel()
		inst.actionCancel = nil
		inst.actionContext = nil
		inst.actionDeadline = time.Time{}

		if res.err != nil {
			if errors.Is(res.err, ErrIntentionallyStopped) {
				// The user stopped it; only a start event brings it back.
				inst.state = instanceParked
				return
			}

			logger.Error("Restart failed", "instance", res.name, "error", res.err)
			if metrics {
				restartsTotal.WithLabelValues("failed").Inc()
			}

			inst.state = instanceIdle
			inst.action = instanceActionRestart
			inst.due = time.Now().Add(inst.restartDelay)
			inst.restartDelay = min(inst.restartDelay*2, maxRestartDelay)

			return
		}

		if res.moot {
			logger.Debug("Restart moot, the instance is running again", "instance", inst.name)
		} else {
			logger.Info("Restarted", "instance", inst.name)
			if metrics {
				restartsTotal.WithLabelValues("success").Inc()
			}
		}
		instanceStarted(inst, time.Now())
	case instanceResultStatus:
		inst, ok := instances[res.Key()]
		if !ok {
			return
		}

		if res.err != nil {
			logger.Warn("Writing the health status failed",
				"instance", res.name, "status", res.status, "error", res.err)

			// Nothing landed, so forget what reportStatus recorded.
			if inst.status == res.status {
				inst.status = ""
			}

			return
		}

		// Only transitions get here, so this stays quiet on a healthy fleet.
		logger.Info("Health status", "project", res.project, "instance", res.name, "status", res.status)
	}
}
