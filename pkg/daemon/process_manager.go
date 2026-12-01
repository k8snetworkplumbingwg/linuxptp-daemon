package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clockmgr"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
)

const processStartTimeout = 10 * time.Second
const processRestartTimeout = processStartTimeout
const waitingProcessReconcileInterval = 10 * time.Second

// ProcessManager manages a set of ptpProcess
// which could be ptp4l, phc2sys or timemaster.
// Processes in ProcessManager will be started
// or stopped simultaneously.
type ProcessManager struct {
	eventMu  sync.Mutex // event handling and retirement share the installed graph
	apply    *event.Apply
	starting sync.Map // initial startup and the event loop may start the same process

	process        []process.Process
	waitingProcess []process.Process
	eventsIn       chan event.Event
	eventsOut      chan event.Event
	statsIn        <-chan process.EventStats
	latestStats    process.EventStats // updated only from the processed-snapshot channel
	processOnce    sync.Once
	clockMgr       *clockmgr.ClockManager
	daemon         *Daemon
}

// findProcessesByName returns a list of processes with the given name
func (pm *ProcessManager) findProcessesByName(name string) []process.Process {
	var procs []process.Process
	for _, proc := range pm.process {
		if proc.Name() == name {
			procs = append(procs, proc)
		}
	}
	return procs
}

func startProcessWithRetry(ctx context.Context, p process.Process, timeout time.Duration) error {
	timeoutCh := time.After(timeout)
	var lastErr error
	for retryCount := 0; ; retryCount++ {
		select {
		case <-ctx.Done():
			glog.Infof("exiting start for %s in profile %s, context cancelled", p.Name(), getProfileName(p.Profile()))
			return nil
		case <-timeoutCh:
			return fmt.Errorf("failed to start %s after %d attempts: %s", p.Name(), retryCount, lastErr)
		default:
			err := p.Start(ctx)
			if err != nil {
				lastErr = err
				glog.Errorf("failed to start process %s: %s, retrying...", p.Name(), err)
				time.Sleep(500 * time.Millisecond)
				continue
			}
			return nil
		}
	}
}

func (pm *ProcessManager) forEachProcess(fn func(process.Process)) {
	for _, p := range pm.process {
		for _, d := range p.DependentProcesses() {
			fn(d)
		}
		fn(p)
	}
}

func (pm *ProcessManager) startProcess(ctx context.Context, p process.Process) error {
	done := make(chan struct{})
	if _, starting := pm.starting.LoadOrStore(p, done); starting {
		return nil
	}
	defer pm.starting.Delete(p)
	defer close(done)
	if err := startProcessWithRetry(ctx, p, processStartTimeout); err != nil {
		glog.Errorf("Failed to start process: %s", err)
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if pm.daemon != nil {
		if profile := p.Profile(); profile != nil {
			pm.daemon.pluginManager.AfterRunPTPCommand(profile, p.Name())
		}
	}
	p.SyncInitialState()
	return nil
}

// StartProcesses initiates the event forwarding and starts processes with Immediate conditions.
func (pm *ProcessManager) StartProcesses(ctx context.Context) error {
	pm.processOnce.Do(func() { go pm.processEvents(ctx) }) // the loop outlives each apply
	if pm.apply != nil {
		ctx = pm.apply.Context
	}
	immediate := process.Immediate{}
	var startErrors []error
	pm.forEachProcess(func(p process.Process) {
		if st := p.State(); st != process.Created && st != process.Stopped {
			return
		}
		cond := process.GetCondition(p, process.ActionStart, immediate)
		if _, imm := cond.(process.Immediate); imm {
			if err := pm.startProcess(ctx, p); err != nil {
				startErrors = append(startErrors, fmt.Errorf("start %s[%s]: %w", p.Name(), p.ConfigName(), err))
			}
			return
		}
		glog.Infof("ProcessManager: waiting to start %s until %s", p.Name(), cond)
	})
	return errors.Join(startErrors...)
}

func (pm *ProcessManager) processEvents(ctx context.Context) {
	reconcileTicker := time.NewTicker(waitingProcessReconcileInterval)
	defer reconcileTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			glog.V(20).Info("ProcessManager: event forwarder stopped (context cancelled)")
			return
		case ev, ok := <-pm.eventsIn:
			if !ok {
				glog.V(20).Info("ProcessManager: event forwarder stopped (inbound closed)")
				return
			}
			pm.withApply(ctx, func(ctx context.Context) { pm.dispatchEvent(ctx, ev) })
		case stats, ok := <-pm.statsIn:
			if !ok {
				pm.statsIn = nil
				pm.withApply(ctx, func(context.Context) { pm.latestStats = process.EventStats{} })
				continue
			}
			pm.withApply(ctx, func(ctx context.Context) {
				if pm.apply.Accepts(stats.ApplyGeneration) {
					pm.latestStats = stats
					pm.reconcileWaiting(ctx)
				}
			})
		case <-reconcileTicker.C:
			pm.withApply(ctx, pm.reconcileWaiting)
		}
	}
}

func (pm *ProcessManager) withApply(ctx context.Context, handle func(context.Context)) {
	// Event effects must finish before retirement can touch the graph.
	pm.eventMu.Lock()
	defer pm.eventMu.Unlock()
	if pm.apply != nil {
		ctx = pm.apply.Context
	}
	if ctx.Err() == nil {
		handle(ctx)
	}
}

func (pm *ProcessManager) dispatchEvent(ctx context.Context, ev event.Event) {
	if !pm.apply.Accepts(ev.ApplyGeneration) {
		return
	}
	if update, ok := ev.Data.(*event.ProcessUpdate); ok {
		if p, found := pm.findProcess(ev).(*ptpProcess); found {
			p.enqueueSourceUpdate(update)
		}
		return
	}
	ps, isPS := ev.Data.(*event.ProcessStatusData)
	if isPS {
		if p := pm.findProcess(ev); p != nil {
			UpdateProcessStatusMetrics(p.Name(), p.ConfigName(), ps.Status)
		}
	}
	if !isPS || ps.Status == PtpProcessDown {
		select {
		case pm.eventsOut <- ev:
		case <-ctx.Done():
			return
		}
	}
	if isPS && ps.Status == PtpProcessDown {
		pm.handleProcessDown(ctx, ev)
	}
	pm.evalActions(ctx, ev)
}

func (pm *ProcessManager) installApply(apply *event.Apply) {
	// Join the last admitted handler, or publish the complete replacement graph.
	pm.eventMu.Lock()
	defer pm.eventMu.Unlock()
	pm.apply = apply
	pm.latestStats = process.EventStats{}
	pm.waitingProcess = nil
}

func waitingOnCondition(p process.Process) bool {
	switch p.State() {
	case process.Created:
		return nil != process.GetCondition(p, process.ActionStart, nil)
	case process.Stopping, process.Stopped, process.Dead:
		return nil != process.GetCondition(p, process.ActionRestart, nil)
	case process.Starting, process.Running:
		return nil != process.GetCondition(p, process.ActionStop, nil)
	}
	return false
}

func (pm *ProcessManager) getWaitingProcesses() []process.Process {
	var waiting []process.Process
	pm.forEachProcess(func(p process.Process) {
		if waitingOnCondition(p) {
			waiting = append(waiting, p)
		}
	})
	return waiting
}

// sourceProcessUp reports whether the process with the given name and config
// is currently starting or running. Dependent processes are considered too.
func (pm *ProcessManager) sourceProcessUp(name, cfg string) bool {
	found := false
	pm.forEachProcess(func(p process.Process) {
		if found || p.Name() != name {
			return
		}
		if cfg != "" && p.ConfigName() != cfg {
			return
		}
		switch p.State() {
		case process.Starting, process.Running:
			found = true
		}
	})
	return found
}

// reconcileWaiting evaluates persistent conditions against current process
// state and the latest received clock snapshot. It never queries ClockManager.
// Periodic reconciliation also recovers late or missed process prerequisites.
func (pm *ProcessManager) reconcileWaiting(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	pm.waitingProcess = pm.getWaitingProcesses()
	// A plugin/process event may be selected while a newer snapshot is already
	// queued. Use that pushed value rather than evaluating an older cached state.
	select {
	case stats, ok := <-pm.statsIn:
		if ok && pm.apply.Accepts(stats.ApplyGeneration) {
			pm.latestStats = stats
		} else if !ok {
			pm.statsIn = nil
			pm.latestStats = process.EventStats{}
		}
	default:
	}
	hasChanged := false
	for _, p := range pm.waitingProcess {
		st := p.State()
		if ctx.Err() != nil || st == process.Starting || st == process.Stopping {
			continue
		}
		action, defaultCondition := stateTransitionAction(st)
		cond := process.GetCondition(p, action, defaultCondition)
		sc, ok := cond.(process.StateAwareCondition)
		if !ok {
			continue
		}
		if sc.MetByCurrentState(p, pm.sourceProcessUp, pm.latestStats) {
			switch action {
			case process.ActionStart, process.ActionRestart:
				glog.Infof("ProcessManager: %s condition %s satisfied by current state, starting", p.Name(), cond)
				pm.startProcess(ctx, p)
			case process.ActionStop:
				glog.Infof("ProcessManager: %s stop condition %s satisfied by current state", p.Name(), cond)
				p.Stop()
			}
			hasChanged = true
		}
	}
	if hasChanged {
		pm.waitingProcess = pm.getWaitingProcesses()
	}
}

// stateTransitionAction returns how a process should transition its state, and when we would prefer it to.
func stateTransitionAction(s process.State) (process.Action, process.Condition) {
	switch s {
	case process.Created:
		return process.ActionStart, process.Immediate{}
	case process.Dead:
		return process.ActionRestart, process.Immediate{}
	case process.Stopped:
		return process.ActionRestart, process.Never{}
	case process.Running:
		return process.ActionStop, process.Never{}
	default:
		panic("unhandled default case")
	}
}

func (pm *ProcessManager) evalActions(ctx context.Context, ev event.Event) {
	if ctx.Err() != nil {
		return
	}
	pm.waitingProcess = pm.getWaitingProcesses()
	if len(pm.waitingProcess) == 0 {
		return
	}

	// This path observes transient process/plugin events (and resets composite
	// event history). Clock readiness is evaluated only during reconciliation,
	// using snapshots pushed after clock processing.
	stats := process.EventStats{}

	hasChanged := false

	for _, p := range pm.waitingProcess {
		st := p.State()
		if ctx.Err() != nil || st == process.Starting || st == process.Stopping {
			continue
		}
		action, defaultCondition := stateTransitionAction(st)
		switch action {
		case process.ActionStart, process.ActionRestart:
			if cond := process.GetCondition(p, action, defaultCondition); cond.Met(p, ev, stats) {
				pm.startProcess(ctx, p)
				hasChanged = true
			} else {
				glog.Infof("ProcessManager: waiting to (re)start %s until %s", p.Name(), cond)
			}
		case process.ActionStop:
			if cond := process.GetCondition(p, action, defaultCondition); cond.Met(p, ev, stats) {
				glog.V(2).Infof("ProcessManager: stop condition met for %s (%s) on source=%s", p.Name(), cond, ev.Source)
				p.Stop()
				hasChanged = true
			}
		default:
			continue
		}
	}
	if hasChanged {
		pm.waitingProcess = pm.getWaitingProcesses()
	}
}

func (pm *ProcessManager) handleProcessDown(ctx context.Context, ev event.Event) {
	p := pm.findProcess(ev)
	if p == nil {
		glog.V(2).Infof("ProcessManager: process_status down unmatched source=%s cfg=%s iface=%s",
			ev.Source, ev.CfgName, ev.IFace)
		return
	}

	if p.State() != process.Dead {
		glog.V(2).Infof("ProcessManager: process_status down ignored for %s state=%s source=%s",
			p.Name(), p.State(), ev.Source)
		return
	}
	select {
	case <-ctx.Done():
		return
	default:
	}
	glog.Infof("restarting dead process %s", p.Name())
	if done, starting := pm.starting.Load(p); starting {
		// A child can die while its initial startup hook is still running.
		select {
		case <-done.(chan struct{}):
		case <-ctx.Done():
			return
		}
	}
	if err := startProcessWithRetry(ctx, p, processRestartTimeout); err != nil {
		glog.Errorf("failed to restart %s: %v", p.Name(), err)
	}
}

func (pm *ProcessManager) findProcess(ev event.Event) process.Process {
	for _, p := range pm.process {
		if p.Name() == string(ev.Source) && p.ConfigName() == ev.CfgName {
			return p
		}
		for _, d := range p.DependentProcesses() {
			if d.Name() == string(ev.Source) && d.ConfigName() == ev.CfgName {
				return d
			}
		}
	}
	return nil
}

func sendProcessStatusEvent(apply *event.Apply, ch chan<- event.Event, source event.EventSource, cfgName string, clockType event.ClockType, iface string, status int64) {
	apply.Send(ch, event.ProcessStatusEvent(source, cfgName, clockType, iface, status))
}

func (pm *ProcessManager) stopAllProcesses() {
	for _, p := range pm.process {
		glog.Infof("stopping process.... %s", p.Name())
		depProcesses := p.DependentProcesses()
		for i := len(depProcesses) - 1; i >= 0; i-- {
			d := depProcesses[i]
			glog.Infof("Stopping %s", d.Name())
			stopAndWait(d)
		}

		glog.Infof("Stopping %s", p.Name())
		stopAndWait(p)
		if p, ok := p.(*ptpProcess); ok {
			p.depProcess = nil
			p.hasCollectedMetrics = false

			// Cleanup metrics
			deleteMetrics(p.ifaces, p.haProfile, p.name, p.configName, p.messageTag)

			if p.name == event.Synce4lProcessName && p.syncERelations != nil {
				deleteSyncEMetrics(p.name, p.configName, p.syncERelations)
			}
		}

		glog.Infof("Stopped %s", p.Name())
	}
}

// Called after start admission has closed, so Wait cannot race a new start.
func stopAndWait(p process.Process) {
	if err := p.Stop(); err != nil {
		glog.Errorf("stopping %s[%s]: %v", p.Name(), p.ConfigName(), err)
	}
	switch p := p.(type) {
	case *ptpProcess:
		if p.runDone != nil {
			<-p.runDone
		}
	case *GPSD:
		p.wg.Wait()
	case *GpsPipe:
		p.wg.Wait()
	case *PMCProcess:
		p.wg.Wait()
	case interface{ Wait() }:
		p.Wait()
	}
}

// pendingDelayedStart is true when the process has not been started yet and
// its ActionStart condition is not Immediate (e.g. delayed phc2sys).
func pendingDelayedStart(p process.Process) bool {
	if p == nil {
		return false
	}
	// Check if the process has a non-Immediate start condition.
	// If it does, it's intentionally delayed and should be skipped in readiness checks.
	_, immediate := process.GetCondition(p, process.ActionStart, process.Immediate{}).(process.Immediate)
	return !immediate
}
