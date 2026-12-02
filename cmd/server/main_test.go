package main

import "testing"

func TestParseProcMemTotalBytes(t *testing.T) {
	rpi0 := "MemTotal:         442368 kB\nMemFree:          123456 kB\n"
	got, ok := parseProcMemTotalBytes(rpi0)
	if !ok || got != 442368*1024 {
		t.Fatalf("expected %d, true; got %d, %v", 442368*1024, got, ok)
	}
	if got >= lowRAMThresholdBytes {
		t.Fatalf("expected RPi0 RAM (%d) to be below lowRAMThresholdBytes (%d)", got, lowRAMThresholdBytes)
	}

	x86 := "MemTotal:       16384000 kB\nMemAvailable:   12000000 kB\n"
	gotX86, okX86 := parseProcMemTotalBytes(x86)
	if !okX86 || gotX86 < lowRAMThresholdBytes {
		t.Fatalf("expected x86 RAM >= 1 GiB, got %d, %v", gotX86, okX86)
	}

	if _, ok := parseProcMemTotalBytes("MemFree: 1000 kB\n"); ok {
		t.Fatalf("expected false when MemTotal is missing")
	}
}
