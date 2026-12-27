package updatecheck

import (
	"testing"
	"time"
)

func TestCacheFreshnessBoundaries(t *testing.T) {
	now := time.Now()
	for age, want := range map[time.Duration]bool{-1: false, 0: true, checkInterval - 1: true, checkInterval: false} {
		if (cache{LastCheck: now.Add(-age)}).fresh(now) != want {
			t.Errorf("age %v, want fresh %v", age, want)
		}
	}
}
