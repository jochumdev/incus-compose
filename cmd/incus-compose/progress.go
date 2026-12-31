package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/lxc/incus/v7/shared/units"

	"github.com/lxc/incus-compose/client"
	"github.com/lxc/incus-compose/internal/progress"
)

// progressRenderer bridges client lifecycle hooks and progress callbacks into
// an internal/progress Processor.
type progressRenderer struct {
	proc      progress.Processor
	mode      string
	operation string

	mu        sync.Mutex
	logWriter io.Writer
	outWriter io.Writer
	attached  map[*client.Client]bool
	stopped   bool
	hasError  bool
}

func newProgressRenderer(out io.Writer, mode string, noColor bool, operation string) *progressRenderer {
	m := strings.ToLower(mode)

	var proc progress.Processor
	switch m {
	case "tty":
		proc = progress.TTY(out, progress.WithNoColor(noColor))
	case "plain":
		proc = progress.Plain(out)
	case "json":
		proc = progress.JSON(out)
	case "quiet":
		proc = progress.Quiet(out)
	default:
		proc = progress.Auto(out, progress.WithNoColor(noColor))
	}

	return &progressRenderer{
		proc:      proc,
		mode:      m,
		operation: operation,
		attached:  map[*client.Client]bool{},
	}
}

// StartGlobal activates the processor, routes logs and standard output when
// the stream is owned by the block, and registers the global progress callback.
func (p *progressRenderer) StartGlobal(ctx context.Context, gc *client.GlobalClient) {
	p.proc.Start(ctx, p.operation)

	if progress.IsTTY(p.proc) || p.mode == "json" {
		p.mu.Lock()
		p.logWriter = gc.SwapStderr(p.proc.Writer())
		p.outWriter = gc.SwapStdout(p.proc.Writer())
		p.mu.Unlock()
	}

	gc.SetProgressHandler(p.handle)
}

// Attach registers the lifecycle hooks on c once so its actions report into
// this renderer.
func (p *progressRenderer) Attach(c *client.Client) {
	p.mu.Lock()
	if p.attached[c] {
		p.mu.Unlock()
		return
	}
	p.attached[c] = true
	p.mu.Unlock()

	c.AddHookBefore(func(_ context.Context, action client.Action, r client.Resource, _ client.Options, herr error) error {
		p.markStart(action, r)
		return herr
	})

	c.AddHookAfter(func(_ context.Context, action client.Action, r client.Resource, opts client.Options, herr error) error {
		p.markDone(action, r, opts, herr)
		return herr
	})
}

// Start activates the processor on c's global client and attaches c's hooks.
func (p *progressRenderer) Start(ctx context.Context, c *client.Client) {
	p.StartGlobal(ctx, c.Global())
	p.Attach(c)
}

// StopGlobal detaches the progress handler, flushes the final frame, and
// restores output routing.
func (p *progressRenderer) StopGlobal(gc *client.GlobalClient) {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	p.stopped = true
	hasError := p.hasError
	logWriter := p.logWriter
	outWriter := p.outWriter
	p.logWriter = nil
	p.outWriter = nil
	p.mu.Unlock()

	gc.SetProgressHandler(nil)
	p.proc.Done(!hasError)

	if logWriter != nil {
		gc.SwapStderr(logWriter)
	}
	if outWriter != nil {
		gc.SwapStdout(outWriter)
	}
}

// Stop detaches the progress handler, flushes the final frame, and restores
// output routing.
func (p *progressRenderer) Stop(c *client.Client) {
	p.StopGlobal(c.Global())
}

func (p *progressRenderer) handle(action client.Action, r client.Resource, _ client.Options, prog client.Progress) {
	p.mu.Lock()
	stopped := p.stopped
	p.mu.Unlock()
	if stopped {
		return
	}

	ev := progress.Event{
		ID:      resourceProgressID(r),
		Status:  progress.Working,
		Text:    workingText(action),
		Details: prog.Text,
	}
	if prog.Percent >= 0 {
		ev.Percent = prog.Percent
		ev.HasPercent = true
	}

	p.proc.On(ev)
}

func (p *progressRenderer) markStart(action client.Action, r client.Resource) {
	p.mu.Lock()
	stopped := p.stopped
	p.mu.Unlock()
	if stopped {
		return
	}

	p.proc.On(progress.Event{
		ID:     resourceProgressID(r),
		Status: progress.Working,
		Text:   workingText(action),
	})
}

func (p *progressRenderer) markDone(action client.Action, r client.Resource, opts client.Options, err error) {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}

	ev := progress.Event{
		ID:     resourceProgressID(r),
		Status: progress.Done,
		Text:   doneText(action),
	}

	if err != nil {
		ev.Details = err.Error()

		// An ensure without create only looks, and finding nothing is no failure.
		lookup := action == client.ActionEnsure && !opts.Create && errors.Is(err, client.ErrNotFound)
		if lookup || client.Severity(err) <= client.SeverityWarn {
			ev.Status = progress.Warning
			ev.Text = "Warning"
		} else {
			p.hasError = true
			ev.Status = progress.Error
			ev.Text = "Error"
		}
	} else {
		sz, ok := r.(interface{ Size() int64 })
		if ok && sz.Size() > 0 {
			ev.Details = units.GetByteSizeString(sz.Size(), 1)
		}
	}
	p.mu.Unlock()

	p.proc.On(ev)
}

func resourceProgressID(r client.Resource) string {
	return fmt.Sprintf("%s %s", r.Kind(), r.Name())
}

func workingText(action client.Action) string {
	switch action {
	case client.ActionEnsure:
		return "Ensuring"
	case client.ActionDelete:
		return "Deleting"
	case client.ActionStart:
		return "Starting"
	case client.ActionStop:
		return "Stopping"
	case client.ActionPause:
		return "Pausing"
	case client.ActionUnpause:
		return "Unpausing"
	case client.ActionBackup:
		return "Backing up"
	case client.ActionRestore:
		return "Restoring"
	default:
		return string(action)
	}
}

func doneText(action client.Action) string {
	switch action {
	case client.ActionEnsure:
		return "Ensured"
	case client.ActionDelete:
		return "Deleted"
	case client.ActionStart:
		return "Started"
	case client.ActionStop:
		return "Stopped"
	case client.ActionPause:
		return "Paused"
	case client.ActionUnpause:
		return "Unpaused"
	case client.ActionBackup:
		return "Backed up"
	case client.ActionRestore:
		return "Restored"
	default:
		return string(action) + " done"
	}
}
