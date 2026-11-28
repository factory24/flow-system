package database

import (
	"testing"
	"time"
)

func TestEnvDuration(t *testing.T) {
	t.Setenv("X_DUR", "90s")
	if got := envDuration("X_DUR", time.Minute); got != 90*time.Second {
		t.Fatalf("got %v", got)
	}
	t.Setenv("X_DUR", "nonsense")
	if got := envDuration("X_DUR", time.Minute); got != time.Minute {
		t.Fatalf("bad value must keep the default, got %v", got)
	}
	if got := envDuration("X_UNSET", 5*time.Minute); got != 5*time.Minute {
		t.Fatalf("unset must keep the default, got %v", got)
	}
}
