package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/client"
)

type fakeResource struct {
	kind client.Kind
	name string
	size int64
}

func (f fakeResource) Kind() client.Kind {
	if f.kind != "" {
		return f.kind
	}

	return client.KindImage
}
func (f fakeResource) Name() string      { return f.name }
func (f fakeResource) IncusName() string { return f.name }
func (f fakeResource) Priority() int     { return 0 }
func (f fakeResource) IsEnsured() bool   { return true }
func (f fakeResource) Created() bool     { return false }
func (f fakeResource) Size() int64       { return f.size }

func TestProgressPlainLifecycle(t *testing.T) {
	t.Parallel()

	buf := &bytes.Buffer{}
	c := client.NewOfflineClient(t.Context(), "progress")
	p := newProgressRenderer(buf, "plain", true, "up")
	p.Start(t.Context(), c)

	img := fakeResource{kind: client.KindImage, name: "alpine"}
	inst := fakeResource{kind: client.KindInstance, name: "web"}
	db := fakeResource{kind: client.KindInstance, name: "db"}

	p.markStart(client.ActionEnsure, img)
	p.handle(client.ActionEnsure, img, client.Options{}, client.Progress{Percent: 42, Text: "42% (3.1MB/s)"})
	p.markDone(client.ActionEnsure, img, nil)

	p.markStart(client.ActionStart, inst)
	p.markDone(client.ActionStart, inst, client.ErrRunning)

	p.markStart(client.ActionStart, db)
	p.markDone(client.ActionStart, db, assert.AnError)

	p.Stop(c)

	out := buf.String()
	assert.Contains(t, out, "image alpine Ensuring")
	assert.Contains(t, out, "image alpine Ensuring 42% (3.1MB/s)")
	assert.Contains(t, out, "image alpine Ensured")
	assert.Contains(t, out, "instance web Warning "+client.ErrRunning.Error())
	assert.Contains(t, out, "instance db Error "+assert.AnError.Error())
}

func TestProgressJSONLifecycle(t *testing.T) {
	t.Parallel()

	buf := &bytes.Buffer{}
	c := client.NewOfflineClient(t.Context(), "progress")
	p := newProgressRenderer(buf, "json", true, "up")
	p.Start(t.Context(), c)

	img := &fakeResource{kind: client.KindImage, name: "alpine"}
	p.markStart(client.ActionEnsure, img)
	img.size = 5 * 1024 * 1024
	p.handle(client.ActionEnsure, img, client.Options{}, client.Progress{Percent: 50, Text: "pulling"})
	p.markDone(client.ActionEnsure, img, nil)
	p.Stop(c)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 3)

	var ev map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &ev))
	assert.Equal(t, "image alpine", ev["id"])
	assert.Equal(t, "Working", ev["status"])
	assert.Equal(t, "Ensuring", ev["text"])
	assert.Equal(t, "pulling", ev["details"])
	assert.Equal(t, float64(50), ev["percent"])

	ev = map[string]any{}
	require.NoError(t, json.Unmarshal([]byte(lines[2]), &ev))
	assert.Equal(t, "image alpine", ev["id"])
	assert.Equal(t, "Done", ev["status"])
	assert.Equal(t, "Ensured", ev["text"])
	assert.NotEmpty(t, ev["details"])
}

func TestProgressQuietMode(t *testing.T) {
	t.Parallel()

	buf := &bytes.Buffer{}
	c := client.NewOfflineClient(t.Context(), "progress")
	p := newProgressRenderer(buf, "quiet", true, "up")
	p.Start(t.Context(), c)

	img := fakeResource{kind: client.KindImage, name: "alpine"}
	p.markStart(client.ActionEnsure, img)
	p.markDone(client.ActionEnsure, img, nil)
	p.Stop(c)

	assert.Empty(t, buf.String())
}

func TestProgressTTYLogInterleavingAndStopFlush(t *testing.T) {
	t.Parallel()

	buf := &bytes.Buffer{}
	c := client.NewOfflineClient(t.Context(), "progress")
	p := newProgressRenderer(buf, "tty", true, "up")
	p.Start(t.Context(), c)

	img := fakeResource{kind: client.KindImage, name: "alpine"}
	p.markStart(client.ActionEnsure, img)

	// Write a partial log line through the swapped stderr writer; it should
	// flush cleanly when Stop runs.
	_, err := p.proc.Writer().Write([]byte("trailing partial log"))
	require.NoError(t, err)

	p.markDone(client.ActionEnsure, img, nil)

	// Stop is idempotent.
	p.Stop(c)
	p.Stop(c)

	out := buf.String()
	assert.Contains(t, out, "trailing partial log")
	assert.Contains(t, out, "[+] up 1/1")
	assert.Contains(t, out, "image alpine")
	assert.Contains(t, out, "Ensured")
}

func TestProgressTTYRoutesStdoutOverRenderer(t *testing.T) {
	t.Parallel()

	buf := &bytes.Buffer{}
	original := &bytes.Buffer{}
	c := client.NewOfflineClient(t.Context(), "progress", client.ClientStdout(original))
	p := newProgressRenderer(buf, "tty", true, "build")
	p.Start(t.Context(), c)

	// Builder stdout routes over the renderer while it runs.
	_, err := c.Global().Stdout().Write([]byte("step 1/2\n"))
	require.NoError(t, err)

	p.Stop(c)

	// And returns to the original writer afterwards.
	_, err = c.Global().Stdout().Write([]byte("after stop\n"))
	require.NoError(t, err)

	assert.Contains(t, buf.String(), "step 1/2")
	assert.Equal(t, "after stop\n", original.String())
}

func TestProgressTTYPreservesErrorOnStop(t *testing.T) {
	t.Parallel()

	buf := &bytes.Buffer{}
	c := client.NewOfflineClient(t.Context(), "progress")
	p := newProgressRenderer(buf, "tty", true, "up")
	p.Start(t.Context(), c)

	inst := fakeResource{kind: client.KindInstance, name: "web"}
	p.markStart(client.ActionStart, inst)
	p.markDone(client.ActionStart, inst, assert.AnError)
	p.Stop(c)

	out := buf.String()
	assert.Contains(t, out, "Error")
	assert.Contains(t, out, assert.AnError.Error())
}

func TestSwapWriterRestores(t *testing.T) {
	t.Parallel()

	first := &bytes.Buffer{}
	second := &bytes.Buffer{}
	sw := client.NewSwapWriter(first)

	_, err := sw.Write([]byte("one"))
	require.NoError(t, err)

	old := sw.Swap(second)
	assert.Same(t, first, old)

	_, err = sw.Write([]byte("two"))
	require.NoError(t, err)

	assert.Equal(t, "one", first.String())
	assert.Equal(t, "two", second.String())
}
