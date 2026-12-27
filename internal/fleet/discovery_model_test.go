package fleet

import (
	"testing"
	"time"
)

// Enumerate four changes of the sweep clock or explicit invalidations.
// Track the birth times of the two generations independently.
func TestDiscoveryModel(t *testing.T) {
	for trace := range 1296 {
		now := time.Unix(100000, 0)
		f := &Fetcher{Now: func() time.Time { return now }}
		var d Discovery
		last := d.Next(f)
		releases, calendar := now, now
		ops := trace
		for i := range 4 {
			event := ops % 6
			ops /= 6
			delta := []time.Duration{0, 5*time.Minute - time.Nanosecond, 5 * time.Minute, 6 * time.Hour, -time.Second, 0}[event]
			now = now.Add(delta)
			if event == 5 {
				d = Discovery{}
			}
			reset := delta < 0 || event == 5
			newReleases := reset || now.Sub(releases) >= 5*time.Minute
			newCalendar := reset || now.Sub(calendar) >= 6*time.Hour
			next := d.Next(f)
			if (last.shared != next.shared) != newReleases || (last.calendarCache != next.calendarCache) != newCalendar {
				t.Fatalf("trace %d step %d", trace, i)
			}
			if newReleases {
				releases = now
			}
			if newCalendar {
				calendar = now
			}
			last = next
		}
	}
}
