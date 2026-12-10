package daemon

import (
	"testing"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/stretchr/testify/require"
)

// Exercise real process construction and startup gating without adjusting clocks.
func TestNewPhc2sysProcessExplicitSystemSource(t *testing.T) {
	cases := []struct {
		name    string
		opts    string
		delayed bool
	}{
		{"system source with all four PHCs", "-s CLOCK_REALTIME -c enp1s0f0np0 -c enp1s0f1np1 -c enP2p1s0f0np0 -c enP2p1s0f1np1 -w -n 127 -m", false},
		{"system source after other flags", "-n 127 -c ens4f0 -s CLOCK_REALTIME -w", false},
		{"PHC source with system sink", "-s ens4f0 -c CLOCK_REALTIME -w -n 127", true},
		{"automatic PHC source", "-a -r -n 127", true},
		{"system sink is not system source", "-c CLOCK_REALTIME -w -n 127", true},
		{"source substring is not system clock", "-s CLOCK_REALTIME_OTHER -c ens4f0 -n 127", true},
		{"attached system source", "-sCLOCK_REALTIME -c ens4f0 -w", false},
		{"last separate source is PHC", "-s CLOCK_REALTIME -s ens4f0 -O 0", true},
		{"last separate source is system clock", "-s ens4f0 -s CLOCK_REALTIME -c ens4f0 -w", false},
		{"last attached source is PHC", "-sCLOCK_REALTIME -sens4f0 -O 0", true},
		{"last attached source is system clock", "-sens4f0 -sCLOCK_REALTIME -c ens4f0 -w", false},
		{"attached PHC overrides separate system source", "-s CLOCK_REALTIME -sens4f0 -O 0", true},
		{"separate PHC overrides attached system source", "-sCLOCK_REALTIME -s ens4f0 -O 0", true},
		{"attached system source overrides separate PHC", "-s ens4f0 -sCLOCK_REALTIME -c ens4f0 -w", false},
		{"separate system source overrides attached PHC", "-sens4f0 -s CLOCK_REALTIME -c ens4f0 -w", false},
		{"last of three sources is system clock", "-sCLOCK_REALTIME -s ens4f0 -sCLOCK_REALTIME -c ens4f0 -w", false},
		{"attached source substring is not system clock", "-sCLOCK_REALTIME_OTHER -c ens4f0 -w", true},
	}
	for _, clockType := range []event.ClockType{event.GM, event.TBC} {
		for _, tc := range cases {
			t.Run(string(clockType)+"/"+tc.name, func(t *testing.T) {
				ct := NewCondiitonsTester(t, clockType)
				profile := &ptpv1.PtpProfile{
					Name:        stringPtr("explicit-source"),
					Phc2sysConf: stringPtr("[global]\n"),
					Phc2sysOpts: stringPtr(tc.opts),
				}
				p, err := NewPhc2sysProcess(ct.Env(0, profile, clockType, &ProfileTopology{}))
				require.NoError(t, err)
				stub := ct.AddProcess(p)
				ct.StartProcesses()
				wantStarts := 1
				if tc.delayed {
					wantStarts = 0
				}
				require.Equal(t, wantStarts, stub.Starts(), "only system-clock sources may start before PHC synchronization")
			})
		}
	}
}

func TestPhc2sysUsesSystemClockWithoutSource(t *testing.T) {
	for _, opts := range []*string{nil, stringPtr(""), stringPtr("-c CLOCK_REALTIME -w"), stringPtr("-s")} {
		require.False(t, phc2sysUsesSystemClock(opts))
	}
}
