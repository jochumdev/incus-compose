package enricher

import (
	incusapi "github.com/lxc/incus/v7/shared/api"

	"github.com/lxc/incus-compose/ievent/iutil"
)

// archive is the last event emitted about each subject, so one saying nothing
// new can be stopped before it reaches the chain. Owned by the goroutine Run
// owns.
type archive map[string]*iutil.Event

// lifecycleTransitions are actions that mark a state change the chain must
// see every time, even when the instance data is unchanged. Two restarts with
// no config change between them produce equal events; dropping the second
// leaves consumers like the healthcheck blind to it.
var lifecycleTransitions = map[string]bool{
	incusapi.EventLifecycleInstanceStarted:   true,
	incusapi.EventLifecycleInstanceStopped:   true,
	incusapi.EventLifecycleInstanceRestarted: true,
	incusapi.EventLifecycleInstancePaused:    true,
	incusapi.EventLifecycleInstanceResumed:   true,
	incusapi.EventLifecycleInstanceShutdown:  true,
}

// changed reports whether ev says anything the last event about its subject did
// not, and files it either way.
//
// Only an instance event reaches here: a call carries events and one of its own
// on the instance path alone, and a network read has neither.
func (a archive) changed(ev *iutil.Event) bool {
	key := resourceKey(kindInstance, ev.ProjectName(), ev.Name())

	was := a[key]
	a[key] = ev

	if lifecycleTransitions[ev.Action()] {
		return true
	}

	return !ev.Equal(was)
}

// forget drops what was last said about one instance, so a name that comes back
// is news again.
func (a archive) forget(project, name string) {
	delete(a, resourceKey(kindInstance, project, name))
}
