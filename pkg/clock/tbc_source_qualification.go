package clock

import (
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
)

var sourceGeneration atomic.Uint64

// PTPPortSource identifies a physical upstream PTP port. Other input kinds can
// implement utils.QualificationSource without depending on PTP port names.
type PTPPortSource struct {
	Port string
}

// Equal reports whether other identifies the same PTP port.
func (s PTPPortSource) Equal(other utils.QualificationSource) bool {
	port, ok := other.(PTPPortSource)
	return ok && s.Port == port.Port
}

// String returns the PTP port's interface name.
func (s PTPPortSource) String() string { return s.Port }

type ptpSourceQualification struct {
	state                   *utils.QualificationState
	configuredUpstreamPorts []string
	lastSelectedPort        string
	available               bool
	generation              uint64
	observed                bool
}

func (qlf *ptpSourceQualification) resetGeneration() {
	qlf.state.Reset()
	qlf.available = false
	qlf.generation = sourceGeneration.Add(1)
	qlf.observed = false
}

// EndSourceRun revokes the exited ptp4l run without resetting other T-BC sources.
func (c *TBC) EndSourceRun(generation uint64) (string, bool) {
	qlf := c.ptpSource
	if qlf == nil || qlf.generation != generation {
		return "", false
	}
	qlf.resetGeneration()
	c.evaluateState()
	return qlf.lastSelectedPort, true
}

func (qlf *ptpSourceQualification) source() utils.QualificationSource {
	if qlf.lastSelectedPort == "" {
		return nil
	}
	return PTPPortSource{Port: qlf.lastSelectedPort}
}

// ConfigureSourceQualification installs the upstream policy before processes start.
func (c *TBC) ConfigureSourceQualification(configuredUpstreamPorts []string, policy utils.QualificationConfig) (uint64, error) {
	state, err := utils.NewQualificationState(policy)
	if err == nil && len(configuredUpstreamPorts) == 0 {
		err = fmt.Errorf("source qualification requires upstream TR ports")
	}
	c.ptpSource = nil
	if err != nil {
		return 0, err
	}
	generation := sourceGeneration.Add(1)
	c.ptpSource = &ptpSourceQualification{
		state: state, configuredUpstreamPorts: slices.Clone(configuredUpstreamPorts), generation: generation,
	}
	return generation, nil
}

// SourceQualification returns clock-owned upstream readiness, independently of aggregate InSync.
func (c *TBC) SourceQualification(cfg string) (event.SourceQualification, bool) {
	qlf := c.ptpSource
	if qlf == nil || cfg != c.cfgName {
		return event.SourceQualification{}, false
	}
	return event.SourceQualification{SourceType: event.PTP4l, IFace: qlf.lastSelectedPort, Generation: qlf.generation,
		QualificationResult: utils.QualificationResult{Source: qlf.source(), Qualified: qlf.state.Qualified()}}, true
}

// ObserveSource evaluates a raw observation and reports whether the process needs an update.
func (c *TBC) ObserveSource(ev event.Event, observation *event.PTPSourceObservation) (event.SourceQualification, bool) {
	qlf := c.ptpSource
	if qlf == nil || ev.Source != event.PTP4l || ev.CfgName != c.cfgName || observation.Generation != qlf.generation {
		return event.SourceQualification{}, false
	}
	wasAvailable := qlf.available
	var result utils.QualificationResult
	switch {
	case observation.SourceLost:
		qlf.available = false
		result = qlf.state.Reset()
	case observation.PortRole != nil:
		role := *observation.PortRole
		if !slices.Contains(qlf.configuredUpstreamPorts, ev.IFace) || role == parserconstants.PortRoleUnknown {
			return event.SourceQualification{}, false
		}
		if role == parserconstants.PortRoleSlave {
			if qlf.lastSelectedPort == ev.IFace && qlf.available {
				return event.SourceQualification{}, false
			}
			qlf.lastSelectedPort = ev.IFace
			qlf.available = true
			// Old upstream details must not masquerade as a still-locked source.
			d := c.GetData(event.PTP4l)
			d.Details = nil
			d.Window = utils.NewWindow(event.WindowSize)
		} else if qlf.lastSelectedPort == ev.IFace && qlf.available {
			qlf.available = false
		} else {
			return event.SourceQualification{}, false
		}
		result = qlf.state.Reset()
	default:
		if observation.ServoState == "" || (ev.IFace != "" && ev.IFace != "master" && ev.IFace != qlf.lastSelectedPort) {
			return event.SourceQualification{}, false
		}
		result = qlf.state.Evaluate(utils.QualificationSample{Source: qlf.source(), Offset: observation.Offset, ServoState: observation.ServoState,
			SourceAvailable: qlf.available && (observation.ServoState == "s2" || observation.ServoState == "s3")})
	}
	if observation.ClockID != "" {
		c.leadingClockData.clockID = observation.ClockID
	}
	inputChanged := !qlf.observed || result.Changed
	qlf.observed = true
	decision := event.SourceQualification{SourceType: event.PTP4l, IFace: qlf.lastSelectedPort, Generation: qlf.generation, QualificationResult: result}
	if result.Changed || qlf.available != wasAvailable || observation.SourceLost {
		c.evaluateState()
	}
	return decision, inputChanged
}
