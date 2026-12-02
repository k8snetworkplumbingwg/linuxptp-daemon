package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/hardwareconfig"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
)

type sourceQualificationPolicy struct {
	applicable bool // Only the T-BC TR profile owns an upstream qualification policy.
	config     utils.QualificationConfig
}

type sourceQualificationRuntime struct {
	clockID     string
	hasHardware bool

	mu         sync.Mutex // scanner, update handler, worker, and teardown
	closed     bool
	generation uint64
	ctx        context.Context
	pending    []bool // ordered qualification transitions for this generation
	workerDone chan struct{}
}

const (
	maxPendingSourceActions = 100
	tbcHoldoverEntryHook    = "tbc-ho-entry"
	tbcHoldoverExitHook     = "tbc-ho-exit"
)

func (p *ptpProcess) configureSourceQualification(policy sourceQualificationPolicy) error {
	if len(p.tBCAttributes.trIfaceNames) == 0 {
		return fmt.Errorf("source qualification requires upstream TR ports")
	}
	hasHardware := p.dn != nil && p.dn.hardwareConfigManager != nil && p.dn.hardwareConfigManager.HasHardwareConfigForProfile(p.nodeProfile)
	if policy.config.UseS3 && !hasHardware {
		return fmt.Errorf("S3 source qualification requires HardwareConfig")
	}
	if p.dn == nil || p.dn.processManager == nil || p.dn.processManager.clockMgr == nil {
		return fmt.Errorf("source qualification requires a clock manager")
	}
	generation, err := p.dn.processManager.clockMgr.ConfigureSourceQualification(p.configName, p.tBCAttributes.trIfaceNames, policy.config)
	if err != nil {
		return err
	}
	clockID := ""
	if p.nodeProfile != nil {
		var clockIDErr error
		clockID, clockIDErr = p.getPTPClockID()
		if clockIDErr != nil {
			glog.Error(clockIDErr)
		}
	}
	p.sourceQualification = &sourceQualificationRuntime{
		generation: generation, clockID: clockID, hasHardware: hasHardware,
	}
	th := getPTPThreshold(p.nodeProfile)
	glog.Infof("Source qualification profile=%s config=%s S3=%t thresholds=%d/%d samples=%d/%d thresholdFallbacks=%t/%t",
		getProfileName(p.nodeProfile), p.configName, policy.config.UseS3,
		policy.config.QualifiedThreshold, policy.config.DisqualifiedThreshold,
		policy.config.QualifiedSamples, policy.config.DisqualifiedSamples,
		th.PtpSourceQualifiedThreshold == nil,
		th.PtpSourceDisqualifiedThreshold == nil)
	return nil
}

func (p *ptpProcess) applySourceCondition(qualified bool) error {
	if p.sourceQualification.hasHardware {
		condition := hardwareconfig.ConditionTypeLost
		if qualified {
			condition = hardwareconfig.ConditionTypeLocked
		}
		return p.dn.hardwareConfigManager.ApplyConditionForProfile(p.nodeProfile, condition)
	}
	if p.pm == nil {
		return nil
	}
	hook := tbcHoldoverEntryHook
	if qualified {
		hook = tbcHoldoverExitHook
	}
	// The legacy dispatcher discards errors; collect them without skipping plugins.
	var failures []error
	for name, handler := range p.pm.Plugins {
		if handler.AfterRunPTPCommand != nil {
			if err := handler.AfterRunPTPCommand(p.pm.Data[name], p.nodeProfile, hook); err != nil {
				failures = append(failures, fmt.Errorf("plugin %s %s: %w", name, hook, err))
			}
		}
	}
	return errors.Join(failures...)
}

func (p *ptpProcess) enqueueSourceUpdate(update *event.ProcessUpdate) {
	qlf := p.sourceQualification
	if qlf == nil {
		return
	}
	qlf.mu.Lock()
	if qlf.closed || update.Generation != qlf.generation {
		qlf.mu.Unlock()
		return
	}
	queued := len(qlf.pending) < maxPendingSourceActions
	if queued {
		qlf.pending = append(qlf.pending, update.Qualified)
		if qlf.workerDone == nil {
			qlf.workerDone = make(chan struct{})
			go p.runSourceActions()
		}
	}
	qlf.mu.Unlock()
	if update.Changed {
		glog.Infof("PTPSourceQualified profile=%s config=%s source=%s port=%s qualified=%t reason=%q samples=%d",
			getProfileName(p.nodeProfile), p.configName, update.SourceType, update.IFace, update.Qualified, update.Reason, update.Samples)
	}
	if !queued {
		glog.Errorf("SOURCE INPUT ACTION QUEUE FULL for %s: DROPPING action qualified=%t", p.configName, update.Qualified)
	}
}

func (p *ptpProcess) runSourceActions() {
	qlf := p.sourceQualification
	for {
		qlf.mu.Lock()
		if len(qlf.pending) == 0 {
			close(qlf.workerDone)
			qlf.workerDone = nil
			qlf.mu.Unlock()
			return
		}
		qualified, generation, ctx, closed := qlf.pending[0], qlf.generation, qlf.ctx, qlf.closed
		qlf.pending = slices.Delete(qlf.pending, 0, 1)
		qlf.mu.Unlock()

		// The clock can reset before the process refreshes its generation on Start.
		current, exists := p.dn.processManager.clockMgr.SourceQualification(p.configName)
		if !exists || current.Generation != generation {
			qlf.mu.Lock()
			if qlf.generation == generation {
				qlf.pending = qlf.pending[:0]
			}
			qlf.mu.Unlock()
			continue
		}
		if qualified && (closed || !p.profileGeneration.Active() || (ctx != nil && ctx.Err() != nil)) {
			continue
		}
		if err := p.applySourceCondition(qualified); err != nil {
			glog.Errorf("PTPSourceQualified hardware apply profile=%s qualified=%t: %v", getProfileName(p.nodeProfile), qualified, err)
		}
	}
}

// forwardSourceData forwards fresh parser facts before metrics mutate them. The
// clock evaluates readiness and sends back decisions, not acknowledgements.
func (p *ptpProcess) forwardSourceData(metrics *parser.Metrics, portEvent *parser.PTPEvent) {
	qlf := p.sourceQualification
	if qlf == nil || p.name != event.Ptp4lProcessName {
		return
	}
	if portEvent != nil && portEvent.Role != parserconstants.PortRoleUnknown {
		port := portEvent.Iface
		if port == "" && portEvent.PortID > 0 && portEvent.PortID <= len(p.ifaces) {
			port = p.ifaces[portEvent.PortID-1].Name
		}
		p.observeSource(port, &event.PTPSourceObservation{PortRole: utils.ToPtr(portEvent.Role)})
	}
	// Summary/port-status lines are not fresh servo measurements.
	if metrics == nil || metrics.ServoState == "" {
		return
	}
	p.observeSource(metrics.Iface, &event.PTPSourceObservation{Offset: metrics.Offset, ServoState: metrics.ServoState})
}

func (p *ptpProcess) observeSource(port string, observation *event.PTPSourceObservation) {
	qlf := p.sourceQualification
	// Scanner/process-exit forwarding and teardown share the publisher state.
	qlf.mu.Lock()
	if qlf.closed || (qlf.ctx != nil && qlf.ctx.Err() != nil) {
		qlf.mu.Unlock()
		return
	}
	observation.Generation = qlf.generation
	observation.ClockID = qlf.clockID
	ev := event.Event{Source: event.PTP4l, CfgName: p.configName, IFace: port, ClockType: p.clockType, Time: time.Now().UnixMilli(), Data: observation}
	select {
	case p.eventCh <- p.profileGeneration.Stamp(ev):
		qlf.mu.Unlock()
		return
	default:
		qlf.mu.Unlock()
		glog.Errorf("SOURCE EVENT CHANNEL FULL for %s[%s]: DROPPING event %s", p.name, p.configName, observation)
	}
}

func (p *ptpProcess) finishSourceRun() {
	qlf := p.sourceQualification
	qlf.close()
	if !p.profileGeneration.Active() {
		return // The retiring profile is discarding the clock.
	}
	qlf.mu.Lock()
	generation := qlf.generation
	qlf.mu.Unlock()
	if p.dn.processManager.clockMgr.EndSourceRun(p.configName, generation, p.profileGeneration) {
		// Apply a terminal loss directly: the exited child no longer accepts updates.
		if err := p.applySourceCondition(false); err != nil {
			glog.Errorf("PTPSourceQualified hardware loss on exit profile=%s: %v", getProfileName(p.nodeProfile), err)
		}
	}
}

func (qlf *sourceQualificationRuntime) start(ctx context.Context, generation uint64) {
	qlf.mu.Lock()
	if qlf.generation != generation {
		qlf.pending = qlf.pending[:0]
		qlf.generation = generation
	}
	qlf.ctx = ctx
	qlf.closed = false
	qlf.mu.Unlock()
}

// close skips pending enables and joins in-flight writes and pending losses.
func (qlf *sourceQualificationRuntime) close() {
	qlf.mu.Lock()
	qlf.closed = true
	done := qlf.workerDone
	qlf.mu.Unlock()
	if done != nil {
		<-done
	}
}

func closeSourceActions(p process.Process) {
	if ptp, ok := p.(*ptpProcess); ok && ptp.sourceQualification != nil {
		ptp.sourceQualification.close()
	}
}

func sourceQualifiedStartCondition(env ptpProcessEnv) process.Condition {
	var conditions []process.Condition
	if env.topology != nil && env.topology.isHAProfile(getProfileName(env.nodeProfile)) {
		for _, cfg := range haPtp4lConfigs(env.topology) {
			conditions = append(conditions, process.OnSourceQualified{ConfigName: cfg})
		}
	}
	if len(conditions) == 0 {
		return process.OnSourceQualified{ConfigName: getPtp4lConfig(env.runID)}
	}
	return process.Any{Conditions: conditions}
}

// resolveSourceQualificationPolicy always resolves a policy for a T-BC TR profile.
// Optional source settings override defaults; their presence never enables or
// disables qualification. TT-only and HA system-clock profiles have no TR input.
// Resolve threshold fallbacks once, independently of aggregate InSync at runtime.
func resolveSourceQualificationPolicy(profile *ptpv1.PtpProfile) (sourceQualificationPolicy, error) {
	if profileClockType(profile) != TBC || profile.PtpSettings["controllingProfile"] != "" || len(listHAMemberProfiles(profile)) > 0 {
		return sourceQualificationPolicy{}, nil
	}
	th := getPTPThreshold(profile)
	fallback := th.MaxOffsetThreshold
	if th.PtpSourceQualifiedThreshold == nil || th.PtpSourceDisqualifiedThreshold == nil {
		if fallback <= 0 {
			fallback = 100
			if isNtpFailoverEnabled(profile) {
				fallback = 1000
			}
		}
		if value, ok := profile.PtpSettings["inSyncConditionThreshold"]; ok {
			var err error
			fallback, err = strconv.ParseInt(value, 0, 64)
			if err != nil || fallback <= 0 {
				return sourceQualificationPolicy{}, fmt.Errorf("invalid source qualification fallback inSyncConditionThreshold %q", value)
			}
		}
	}
	cfg := utils.QualificationConfig{
		QualifiedThreshold: fallback, DisqualifiedThreshold: fallback,
		QualifiedSamples: 5, DisqualifiedSamples: 5, UseS3: th.PtpSourceUseS3,
	}
	if th.PtpSourceQualifiedThreshold != nil {
		cfg.QualifiedThreshold = *th.PtpSourceQualifiedThreshold
	}
	if th.PtpSourceDisqualifiedThreshold != nil {
		cfg.DisqualifiedThreshold = *th.PtpSourceDisqualifiedThreshold
	}
	for _, count := range []struct {
		value *int64
		dest  *int
	}{
		{th.PtpSourceQualifiedSamples, &cfg.QualifiedSamples},
		{th.PtpSourceDisqualifiedSamples, &cfg.DisqualifiedSamples},
	} {
		if count.value != nil {
			if *count.value < 1 || uint64(*count.value) > uint64(^uint(0)>>1) {
				return sourceQualificationPolicy{}, fmt.Errorf("invalid source qualification sample count %d", *count.value)
			}
			*count.dest = int(*count.value)
		}
	}
	if err := cfg.Validate(); err != nil {
		return sourceQualificationPolicy{}, fmt.Errorf("invalid source qualification policy: %w", err)
	}
	return sourceQualificationPolicy{applicable: true, config: cfg}, nil
}
