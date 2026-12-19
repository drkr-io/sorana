package vclock

import (
	"testing"
	"time"
)

// Timers due at the same instant fire in creation order, including a timer
// a callback creates for that same instant.
func TestSameInstantTimersFireInCreationOrder(t *testing.T) {
	c := New(NewTracker())
	var got []string
	c.AfterFunc(20*time.Millisecond, func() {
		got = append(got, "a")
		c.AfterFunc(0, func() { got = append(got, "d") })
	})
	c.AfterFunc(10*time.Millisecond, func() { got = append(got, "first") })
	c.AfterFunc(20*time.Millisecond, func() { got = append(got, "b") })
	stopped := c.AfterFunc(20*time.Millisecond, func() { got = append(got, "stopped") })
	c.AfterFunc(20*time.Millisecond, func() { got = append(got, "c") })
	if !stopped.Stop() {
		t.Fatal("Stop on a pending timer reported false")
	}
	if err := c.RunFor(time.Second); err != nil {
		t.Fatal(err)
	}
	if want := "first a b c d"; join(got) != want {
		t.Fatalf("fired %q, want %q", join(got), want)
	}
	if now := c.Now().Sub(Epoch); now != time.Second {
		t.Fatalf("Now = Epoch+%v, want Epoch+1s", now)
	}
}

func join(s []string) string {
	out := ""
	for i, x := range s {
		if i > 0 {
			out += " "
		}
		out += x
	}
	return out
}
