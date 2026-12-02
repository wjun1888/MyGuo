package native

import "testing"

func TestAwakeLeaseTransitionsAreIdempotent(t *testing.T) {
	var lease awakeLease
	acquires, releases := 0, 0
	acquire := func() func() {
		acquires++
		return func() { releases++ }
	}

	lease.Set(true, acquire)
	lease.Set(true, acquire)
	if acquires != 1 || releases != 0 {
		t.Fatalf("repeated activation acquired %d times and released %d times", acquires, releases)
	}

	lease.Set(false, acquire)
	lease.Set(false, acquire)
	if acquires != 1 || releases != 1 {
		t.Fatalf("repeated deactivation acquired %d times and released %d times", acquires, releases)
	}

	lease.Set(true, acquire)
	lease.Set(false, acquire)
	if acquires != 2 || releases != 2 {
		t.Fatalf("second lease cycle acquired %d times and released %d times", acquires, releases)
	}
}

func TestAwakeLeaseReleasesAcquisitionWhenDeactivatedMidAcquire(t *testing.T) {
	var lease awakeLease
	releases := 0
	lease.Set(true, func() func() {
		lease.Set(false, nil)
		return func() { releases++ }
	})
	if releases != 1 {
		t.Fatalf("late acquisition release count = %d, want 1", releases)
	}
}
