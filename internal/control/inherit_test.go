package control

import (
	"net/url"
	"testing"
	"time"

	"github.com/guy-uy/unilb/internal/balancer"
)

// After a config reload, the new controller remembers what the old one
// did to the backends they share: the cooldown still holds, rejected
// suggestions stay snoozed, and the history goes on.
func TestInherit(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:1")
	kept, gone := balancer.NewBackend("kept", u, 1), balancer.NewBackend("gone", u, 1)
	s := Settings{Mode: ModeSuggest, Interval: time.Second, MinScale: 10, Cooldown: time.Minute}
	old := New([]*balancer.Backend{kept, gone}, Rules{}, s)
	now := time.Now()
	old.lastChanged[kept], old.lastChanged[gone] = now, now
	old.snoozed[snoozeKey{"kept", ActionDecrease}] = now.Add(rejectSnooze)
	old.snoozed[snoozeKey{"gone", ActionDecrease}] = now.Add(rejectSnooze)
	old.history = []Decision{{Backend: "kept"}}
	old.nextID = 7

	renamed := balancer.NewBackend("gone", u, 1) // same name, a new backend
	c := New([]*balancer.Backend{kept, renamed}, Rules{}, s)
	c.Inherit(old)
	if _, ok := c.lastChanged[kept]; !ok {
		t.Error("the cooldown of a kept backend was forgotten")
	}
	if _, ok := c.lastChanged[renamed]; ok {
		t.Error("a new backend inherited another one's cooldown")
	}
	if _, ok := c.snoozed[snoozeKey{"kept", ActionDecrease}]; !ok {
		t.Error("a rejected suggestion was un-snoozed")
	}
	if _, ok := c.snoozed[snoozeKey{"gone", ActionDecrease}]; ok {
		t.Error("a snooze moved to a different backend of the same name")
	}
	if len(c.history) != 1 || c.nextID != 7 {
		t.Errorf("history %d, next id %d: want them carried over", len(c.history), c.nextID)
	}
	if _, _, err := c.check(Suggestion{Backend: "kept", Scale: 50}, now.Add(time.Second)); err == nil {
		t.Error("the cooldown should still hold right after a reload")
	}
}
