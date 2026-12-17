//go:build linux

package client

import (
	"os"
	"testing"
)

func TestParseProcStat(t *testing.T) {
	tests := []struct {
		name     string
		stat     string
		wantPPID int
		wantComm string
		wantOK   bool
	}{
		{
			name:     "normal process",
			stat:     "12345 (ghostty) S 1000 12345 1000 0 -1 4194304 0",
			wantPPID: 1000,
			wantComm: "ghostty",
			wantOK:   true,
		},
		{
			name:     "process name with spaces and nested parens",
			stat:     "42 (my (weird) proc) S 999 42 999 0 -1",
			wantPPID: 999,
			wantComm: "my (weird) proc",
			wantOK:   true,
		},
		{
			name:   "malformed",
			stat:   "not a stat line",
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ppid, comm, ok := parseProcStat(tc.stat)
			if ok != tc.wantOK || ppid != tc.wantPPID || comm != tc.wantComm {
				t.Fatalf("parseProcStat(%q) = (%d, %q, %v), want (%d, %q, %v)",
					tc.stat, ppid, comm, ok, tc.wantPPID, tc.wantComm, tc.wantOK)
			}
		})
	}
}

func TestReadProcessInfoSelf(t *testing.T) {
	ppid, comm, ok := readProcessInfo(os.Getpid())
	if !ok {
		t.Fatalf("readProcessInfo(self) returned ok=false")
	}
	if ppid != os.Getppid() {
		t.Fatalf("readProcessInfo(self) ppid = %d, want %d", ppid, os.Getppid())
	}
	if comm == "" {
		t.Fatalf("readProcessInfo(self) returned empty comm")
	}
}
