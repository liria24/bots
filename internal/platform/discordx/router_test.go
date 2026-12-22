package discordx

import (
	"testing"

	"github.com/disgoorg/disgo/events"
)

func TestComponentRouterModalGuardAndDispatch(t *testing.T) {
	var eventsSeen []string
	deferGuard := func(meta ComponentRouteMeta, next ComponentHandler) ComponentHandler {
		return func(e *events.ComponentInteractionCreate) {
			if !meta.OpensModal {
				eventsSeen = append(eventsSeen, "defer:"+meta.Pattern)
			}
			next(e)
		}
	}
	router := NewComponentRouter(deferGuard)
	router.HandleComponent("btn:action", func(*events.ComponentInteractionCreate) {
		eventsSeen = append(eventsSeen, "action")
	})
	router.HandleComponentModal("btn:modal", func(*events.ComponentInteractionCreate) {
		eventsSeen = append(eventsSeen, "modal")
	})
	router.HandleComponentPrefixModal("btn:add:", func(*events.ComponentInteractionCreate) {
		eventsSeen = append(eventsSeen, "add")
	})

	if !router.DispatchComponent("btn:action", nil) {
		t.Fatal("expected btn:action handled")
	}
	if !router.DispatchComponent("btn:modal", nil) {
		t.Fatal("expected btn:modal handled")
	}
	if !router.DispatchComponent("btn:add:2", nil) {
		t.Fatal("expected btn:add:2 handled")
	}
	if router.DispatchComponent("btn:unknown", nil) {
		t.Fatal("expected btn:unknown unhandled")
	}
	if !router.IsModalRoute("btn:modal") || !router.IsModalRoute("btn:add:5") || router.IsModalRoute("btn:action") {
		t.Fatal("unexpected IsModalRoute results")
	}

	want := []string{"defer:btn:action", "action", "modal", "add"}
	if len(eventsSeen) != len(want) {
		t.Fatalf("eventsSeen = %v, want %v", eventsSeen, want)
	}
	for i := range want {
		if eventsSeen[i] != want[i] {
			t.Fatalf("eventsSeen[%d] = %q, want %q", i, eventsSeen[i], want[i])
		}
	}
}
