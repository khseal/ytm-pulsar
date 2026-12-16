package main

import (
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBootScriptKeepsTheStationDataDir(t *testing.T) {
	script := bootScript("/data/ytm-pulsar")
	for _, want := range []string{
		bootMarker,
		`[ -f "$YAM_ROOT/env.sh" ]`,
		`YTM_ALICE_DATA="${YTM_ALICE_DATA:-$YAM_ROOT/var}"`,
		"daemon start",
		"daemon stop",
		`YTM_PLAYER="${YTM_PLAYER:-pulsar}"`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("missing %q\n%s", want, script)
		}
	}
	if strings.Contains(script, "/data/yam") {
		t.Fatal(script)
	}
}

func TestDaemonLockExclusive(t *testing.T) {
	dir := t.TempDir()
	first, err := lockDaemon(dir, "supervisor.lock", false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := lockDaemon(dir, "supervisor.lock", true)
	if second != nil {
		second.Close()
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("concurrent lock returned %v, want EWOULDBLOCK", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err = lockDaemon(dir, "supervisor.lock", true)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
}

func TestSupervisorBackoffCapsAtOneMinute(t *testing.T) {
	delay := initialSupervisorDelay
	for _, seconds := range []int{2, 4, 8, 16, 32, 60, 60} {
		if want := time.Duration(seconds) * time.Second; delay != want {
			t.Fatalf("delay is %v, want %v", delay, want)
		}
		delay = nextSupervisorDelay(delay)
	}
}
