package integration

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// TestFloodWaitReschedulesJobs: a Telegram FLOOD_WAIT passed up (wrapped)
// by a job handler must be recognised by the jobs worker as a retry delay,
// so it reschedules without consuming an attempt. jobs does not import tg;
// this pins the two together.
func TestFloodWaitReschedulesJobs(t *testing.T) {
	err := fmt.Errorf("edit caption: %w", tg.FloodWait{Seconds: 38})
	var rd jobs.RetryDelayer
	if !errors.As(err, &rd) {
		t.Fatal("wrapped tg.FloodWait is not a jobs.RetryDelayer")
	}
	if got := rd.RetryDelay(); got != 38*time.Second {
		t.Fatalf("RetryDelay = %v, want 38s", got)
	}
}
