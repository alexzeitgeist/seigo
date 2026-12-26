package sync

import (
	"strconv"
	"testing"
	"time"
)

func TestWritePauseGrowsEndsAndExpires(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	service := &Service{now: func() time.Time { return now }}
	if service.writePaused("item") {
		t.Fatal("paused before any unapplied write")
	}
	// One unapplied write is repeated by the next run.
	if attempts, wait := service.noteUnappliedWrite("item"); attempts != 1 || wait != 0 || service.writePaused("item") {
		t.Fatalf("first unapplied write: attempts %d, wait %s", attempts, wait)
	}
	// Each further one in a row waits longer, up to a day.
	for index, want := range []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
		attempts, wait := service.noteUnappliedWrite("item")
		if attempts != index+2 || wait != want {
			t.Fatalf("unapplied write %d: attempts %d, wait %s, want %s", index+2, attempts, wait, want)
		}
		now = now.Add(want - time.Second)
		if !service.writePaused("item") || service.writePaused("other") {
			t.Fatalf("one second before the end of the %s pause: item paused %t, other paused %t", want, service.writePaused("item"), service.writePaused("other"))
		}
		now = now.Add(time.Second)
		if service.writePaused("item") {
			t.Fatalf("still paused after %s", want)
		}
	}
	// A streak that ended more than a day ago starts over.
	now = now.Add(24*time.Hour + time.Second)
	if attempts, wait := service.noteUnappliedWrite("item"); attempts != 1 || wait != 0 {
		t.Fatalf("after a day without unapplied writes: attempts %d, wait %s", attempts, wait)
	}
	// So does one that a confirmed write ended.
	if attempts, _ := service.noteUnappliedWrite("item"); attempts != 2 || !service.writePaused("item") {
		t.Fatalf("second unapplied write: attempts %d", attempts)
	}
	service.clearWritePause("item")
	if service.writePaused("item") {
		t.Fatal("paused after a confirmed write")
	}
	if attempts, wait := service.noteUnappliedWrite("item"); attempts != 1 || wait != 0 {
		t.Fatalf("after a confirmed write: attempts %d, wait %s", attempts, wait)
	}
	// The destinations that are counted stay bounded; the longest-idle one goes first.
	service.noteUnappliedWrite("item")
	for index := range writePauseLimit + 5 {
		now = now.Add(time.Second)
		service.noteUnappliedWrite("filler-" + strconv.Itoa(index))
	}
	if len(service.pauses) != writePauseLimit {
		t.Fatalf("%d destinations counted, want %d", len(service.pauses), writePauseLimit)
	}
	if _, kept := service.pauses["filler-0"]; kept {
		t.Fatal("the destination that was idle longest was kept")
	}
	if _, kept := service.pauses["item"]; !kept {
		t.Fatal("a destination with a later pause was dropped first")
	}
}
