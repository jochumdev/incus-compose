package enricher

import (
	"testing"
	"time"

	incusapi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/assert"

	"github.com/lxc/incus-compose/ievent/iutil"
)

func TestArchiveLifecycleTransitionsAlwaysPass(t *testing.T) {
	t.Parallel()

	a := archive{}

	// Two restarts with identical data: the second must still pass.
	first := iutil.NewEvent(time.Now(), incusapi.EventLifecycleInstanceRestarted, "p", "app", "")
	second := iutil.NewEvent(time.Now(), incusapi.EventLifecycleInstanceRestarted, "p", "app", "")

	assert.True(t, a.changed(first), "first restart: archive is empty")
	assert.True(t, a.changed(second), "second restart: lifecycle transition always passes (issue #363)")
}

func TestArchiveStartedAndStoppedAlwaysPass(t *testing.T) {
	t.Parallel()

	a := archive{}

	for _, action := range []string{
		incusapi.EventLifecycleInstanceStarted,
		incusapi.EventLifecycleInstanceStopped,
		incusapi.EventLifecycleInstanceRestarted,
		incusapi.EventLifecycleInstancePaused,
		incusapi.EventLifecycleInstanceResumed,
		incusapi.EventLifecycleInstanceShutdown,
	} {
		first := iutil.NewEvent(time.Now(), action, "p", "app", "")
		second := iutil.NewEvent(time.Now(), action, "p", "app", "")

		assert.True(t, a.changed(first), "%s: first event", action)
		assert.True(t, a.changed(second), "%s: second identical event still passes", action)
	}
}

func TestArchiveUpdatedStillDeduplicates(t *testing.T) {
	t.Parallel()

	a := archive{}

	// instance-updated is not a lifecycle transition: identical events dedup.
	first := iutil.NewEvent(time.Now(), incusapi.EventLifecycleInstanceUpdated, "p", "app", "")
	second := iutil.NewEvent(time.Now(), incusapi.EventLifecycleInstanceUpdated, "p", "app", "")

	assert.True(t, a.changed(first), "first update: archive is empty")
	assert.False(t, a.changed(second), "second identical update: deduplicated")
}

func TestArchiveForgetMakesEventNewsAgain(t *testing.T) {
	t.Parallel()

	a := archive{}

	ev := iutil.NewEvent(time.Now(), incusapi.EventLifecycleInstanceUpdated, "p", "app", "")

	assert.True(t, a.changed(ev), "first update")
	assert.False(t, a.changed(ev), "second identical update deduplicated")

	a.forget("p", "app")

	assert.True(t, a.changed(ev), "after forget, same event is news again")
}
