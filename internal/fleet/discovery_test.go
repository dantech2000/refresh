package fleet

import (
	"testing"
	"time"
)

func TestDiscoveryLifetime(t *testing.T) {
	now := time.Unix(1, 0)
	base := &Fetcher{Now: func() time.Time { return now }}
	var d Discovery
	initial := d.Next(base)
	for minute := 1; minute <= 720; minute++ {
		now = now.Add(time.Minute)
		next := d.Next(base)
		if (next.shared != initial.shared) != (minute%5 == 0) || (next.calendarCache != initial.calendarCache) != (minute%360 == 0) {
			t.Fatalf("unexpected catalogue rotation at minute %d", minute)
		}
		fresh := next.Fresh()
		if fresh.shared != nil || fresh.calendarCache != nil {
			t.Fatal("fresh fetch inherited a background cache")
		}
		initial = next
	}
}
