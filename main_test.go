package main

import (
	"testing"
	"time"
)

func TestEnvHelpers(t *testing.T) {
	t.Setenv("TEST_JOAN_STR", "hello")
	if got := env("TEST_JOAN_STR", "def"); got != "hello" {
		t.Errorf("env = %q, want hello", got)
	}
	if got := env("TEST_JOAN_UNSET", "def"); got != "def" {
		t.Errorf("env unset = %q, want def", got)
	}

	t.Setenv("TEST_JOAN_DUR", "42s")
	if got := envDuration("TEST_JOAN_DUR", time.Minute); got != 42*time.Second {
		t.Errorf("envDuration = %v, want 42s", got)
	}
	t.Setenv("TEST_JOAN_DUR_BAD", "not-a-duration")
	if got := envDuration("TEST_JOAN_DUR_BAD", time.Minute); got != time.Minute {
		t.Errorf("envDuration bad = %v, want 1m", got)
	}

	t.Setenv("TEST_JOAN_INT", "42")
	if got := envInt("TEST_JOAN_INT", 1); got != 42 {
		t.Errorf("envInt = %d, want 42", got)
	}
	t.Setenv("TEST_JOAN_INT_BAD", "not-an-int")
	if got := envInt("TEST_JOAN_INT_BAD", 1); got != 1 {
		t.Errorf("envInt bad = %d, want 1", got)
	}
}
