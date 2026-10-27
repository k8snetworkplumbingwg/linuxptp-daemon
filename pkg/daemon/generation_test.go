package daemon

import (
	"testing"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/config"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/stretchr/testify/assert"
)

// TestProcessGenerationAccessors covers the Generation implementations used
// to reject stale process status events.
func TestProcessGenerationAccessors(t *testing.T) {
	profile := &ptpv1.PtpProfile{}

	pmc := NewPMCProcess(0, nil, event.OC, profile, time.Second)
	gpspipe := NewGpsPipeProcess("tag", profile, nil, "")
	gpsd := NewGpsdProcess("", "", "", nil, nil, profile, nil, config.ProcessConfig{})

	gens := []uint64{pmc.Generation(), gpspipe.Generation(), gpsd.Generation()}
	for _, g := range gens {
		assert.NotZero(t, g)
	}
	assert.Equal(t, gens[0]+1, gens[1], "instances get consecutive generations")
	assert.Equal(t, gens[1]+1, gens[2], "instances get consecutive generations")

	// An ExecProcess that was never constructed through the stamping path
	// reports the unattributed zero generation.
	assert.Zero(t, (&ExecProcess{}).Generation())
}
