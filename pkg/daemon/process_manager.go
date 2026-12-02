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

const waitingProcessReconcileInterval = 10 * time.Second

// ProcessManager manages a set of ptpProcess
// which could be ptp4l, phc2sys or timemaster.
// Processes in ProcessManager will be started
// or stopped simultaneously.
type ProcessManager struct {
	eventMu           sync.Mutex // event loop and retirement share the installed graph and starts
	profileGeneration *event.ProfileGeneration
	startTick         uint64
	lastStart         map[process.Process]uint64
	starts            map[process.Process]*processStart
	starting          *processStart
	initialStart      *initialStart

	process       []process.Process
	eventsIn      chan event.Event
	eventsOut     chan event.Event
	statsIn       <-chan process.EventStats
	latestStats   process.EventStats // updated only from the processed-snapshot channel
	processOnce   sync.Once
	eventsDone    chan struct{}
	startRequests chan *initialStart
	clockMgr      *clockmgr.ClockManager
	daemon        *Daemon
}

type initialStart struct {
	profileGeneration *event.ProfileGeneration
	result            chan error
	firstAttemptsLeft int
	errs              []error
}

// initialStartFailures means the graph was installed and only process starts failed.
type initialStartFailures struct{ error }

// Unwrap exposes the individual startup failures to errors.Is and errors.As.
func (e initialStartFailures) Unwrap() error { return e.error }

type processStart struct {
	proc      process.Process
	condition process.StateAwareCondition
	retryAt   uint64 // zero for first attempts; failures wait for the next tick
	initial   bool
	restart   bool // crash recovery does not repeat the startup hooks
	stop      bool
	done      chan struct{}
	err       error // read only after done closes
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

func (pm *ProcessManager) forEachProcess(fn func(process.Process)) {
	for _, p := range pm.process {
		for _, d := range p.DependentProcesses() {
			fn(d)
		}
		fn(p)
	}
}

// startProcess runs off the event loop so startup hooks and hardware reads don't stall forwarding.
func (pm *ProcessManager) startProcess(ctx context.Context, p process.Process, restart bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.Start(ctx); err != nil {
		return err
	}
	if restart || ctx.Err() != nil {
		return ctx.Err()
	}
	if pm.daemon != nil {
		if profile := p.Profile(); profile != nil {
			pm.daemon.pluginManager.AfterRunPTPCommand(profile, p.Name())
		}
	}
	p.SyncInitialState()
	return nil
}

// StartProcesses waits for one attempt per eligible Immediate process, not for retries.
func (pm *ProcessManager) StartProcesses(ctx context.Context) error {
	pm.startEvents(ctx)
	pm.eventMu.Lock()
	generation := pm.profileGeneration
	pm.eventMu.Unlock()
	if generation != nil {
		ctx = generation.Context
	}
	var stop <-chan struct{}
	if pm.daemon != nil {
		stop = pm.daemon.stopCh // Run may still be waiting for startup when main signals shutdown.
	}
	req := &initialStart{profileGeneration: generation, result: make(chan error, 1)}
	for requests := pm.startRequests; ; {
		select {
		case requests <- req:
			requests = nil
		case err := <-req.result:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-stop:
			return context.Canceled
		case <-pm.eventsDone:
			return errors.New("process event loop exited during startup")
		}
	}
}

// startEvents starts one event loop shared by successive profile generations.
func (pm *ProcessManager) startEvents(ctx context.Context) {
	pm.processOnce.Do(func() {
		pm.startRequests = make(chan *initialStart)
		pm.eventsDone = make(chan struct{})
		go func() {
			defer close(pm.eventsDone)
			pm.processEvents(ctx)
		}()
	})
}

// queueInitialStarts admits the first-attempt batch only if its generation is still current and active.
func (pm *ProcessManager) queueInitialStarts(req *initialStart) {
	pm.eventMu.Lock()
	defer pm.eventMu.Unlock()
	if pm.profileGeneration != req.profileGeneration || !req.profileGeneration.Active() {
		req.result <- context.Canceled
		return
	}
	if pm.initialStart != nil {
		req.result <- errors.New("initial startup is already in progress")
		return
	}
	pm.initialStart = req
	immediate := process.Immediate{}
	pm.forEachProcess(func(p process.Process) {
		if st := p.State(); st != process.Created && st != process.Stopped {
			return
		}
		cond := process.GetCondition(p, process.ActionStart, immediate)
		if _, imm := cond.(process.Immediate); imm {
			start := pm.queueStart(processStart{proc: p})
			if !start.initial {
				start.initial = true
				req.firstAttemptsLeft++
			}
			return
		}
		glog.Infof("ProcessManager: waiting to start %s until %s", p.Name(), cond)
	})
	pm.finishInitialStart()
}

// queueStart coalesces requests for the same process without making a retry eligible early.
func (pm *ProcessManager) queueStart(start processStart) *processStart {
	if s := pm.starts[start.proc]; s != nil {
		if start.condition == nil {
			s.stop = false
			if s.done == nil {
				s.condition = nil // An event can satisfy the gate, but cannot advance retryAt.
			}
		}
		return s
	}
	if pm.starts == nil {
		pm.starts = make(map[process.Process]*processStart)
	}
	pm.starts[start.proc] = &start
	return &start
}

// nextStart returns the in-flight attempt or launches the next eligible one in graph order.
func (pm *ProcessManager) nextStart(ctx context.Context) *processStart {
	pm.eventMu.Lock()
	defer pm.eventMu.Unlock()
	if pm.profileGeneration != nil {
		ctx = pm.profileGeneration.Context
	}
	if pm.starting != nil || ctx.Err() != nil || len(pm.starts) == 0 {
		return pm.starting
	}
	if pm.readLatestStats() {
		pm.reconcileWaiting(ctx)
	}
	// Use the existing graph order, not a second queue of process identities.
	pm.forEachProcess(func(p process.Process) {
		s := pm.starts[p]
		if pm.starting != nil || s == nil || s.retryAt > pm.startTick || ctx.Err() != nil {
			return
		}
		if s.retryAt != 0 && pm.initialStart != nil && !s.initial {
			return // Finish the initial pass before admitting retries.
		}
		if s.stop {
			delete(pm.starts, p)
			pm.reportStart(s)
			return
		}
		if s.condition != nil && !s.condition.MetByCurrentState(s.proc, pm.sourceProcessUp, pm.latestStats) {
			if s.retryAt == 0 {
				delete(pm.starts, p)
				pm.reportStart(s)
			} else {
				s.retryAt = pm.startTick + 1
			}
			return
		}
		pm.starting = s
		s.done = make(chan struct{})
		go func() {
			defer close(s.done)
			s.err = pm.startProcess(ctx, s.proc, s.restart)
		}()
	})
	return pm.starting
}

// finishStart handles the worker result, giving a pending stop priority over a retry.
func (pm *ProcessManager) finishStart(s *processStart) {
	pm.eventMu.Lock()
	defer pm.eventMu.Unlock()
	if pm.starting != s {
		return // Retirement already owns the completion.
	}
	pm.starting = nil
	delete(pm.starts, s.proc)
	if !pm.profileGeneration.Active() {
		return
	}
	if pm.lastStart == nil {
		pm.lastStart = make(map[process.Process]uint64)
	}
	pm.lastStart[s.proc] = pm.startTick
	switch {
	case s.stop:
		s.proc.Stop()
	case s.err != nil:
		pm.queueStart(processStart{proc: s.proc, condition: s.condition, restart: s.restart, retryAt: pm.startTick + 1})
	case s.proc.State() == process.Dead:
		// The child exited before its startup hook finished.
		pm.queueRestart(s.proc)
	}
	pm.reportStart(s)
}

// reportStart groups initial failures for the caller and logs failures outside that batch.
func (pm *ProcessManager) reportStart(s *processStart) {
	if s.initial {
		if s.err != nil {
			pm.initialStart.errs = append(pm.initialStart.errs, fmt.Errorf("start %s[%s]: %w", s.proc.Name(), s.proc.ConfigName(), s.err))
		}
		pm.initialStart.firstAttemptsLeft--
		pm.finishInitialStart()
	} else if s.err != nil {
		glog.Errorf("start %s[%s]: %v", s.proc.Name(), s.proc.ConfigName(), s.err)
	}
}

// finishInitialStart releases the caller once all first attempts are accounted for, even with retries queued.
func (pm *ProcessManager) finishInitialStart() {
	if b := pm.initialStart; b != nil && b.firstAttemptsLeft == 0 {
		var err error
		if joined := errors.Join(b.errs...); joined != nil {
			err = initialStartFailures{joined}
		}
		b.result <- err
		pm.initialStart = nil
	}
}

func (pm *ProcessManager) processEvents(ctx context.Context) {
	reconcileTicker := time.NewTicker(waitingProcessReconcileInterval)
	defer reconcileTicker.Stop()
	for {
		start := pm.nextStart(ctx)
		var startDone <-chan struct{}
		if start != nil {
			startDone = start.done
		}
		select {
		case <-ctx.Done():
			glog.V(20).Info("ProcessManager: event forwarder stopped (context cancelled)")
			return
		case req := <-pm.startRequests:
			pm.queueInitialStarts(req)
		case <-startDone:
			pm.finishStart(start)
		case ev, ok := <-pm.eventsIn:
			if !ok {
				glog.V(20).Info("ProcessManager: event forwarder stopped (inbound closed)")
				return
			}
			pm.withProfileGeneration(ctx, func(ctx context.Context) { pm.dispatchEvent(ctx, ev) })
		case stats, ok := <-pm.statsIn:
			if !ok {
				pm.statsIn = nil
				pm.withProfileGeneration(ctx, func(context.Context) { pm.latestStats = process.EventStats{} })
				continue
			}
			pm.withProfileGeneration(ctx, func(ctx context.Context) {
				if pm.profileGeneration.Accepts(stats.ProfileGenerationID) {
					pm.latestStats = stats
					pm.reconcileWaiting(ctx)
				}
			})
		case <-reconcileTicker.C:
			pm.withProfileGeneration(ctx, func(ctx context.Context) {
				pm.startTick++
				pm.reconcileWaiting(ctx)
			})
		}
	}
}

// withProfileGeneration uses the current generation's context when one is installed.
func (pm *ProcessManager) withProfileGeneration(ctx context.Context, handle func(context.Context)) {
	// Event effects must finish before retirement can touch the graph.
	pm.eventMu.Lock()
	defer pm.eventMu.Unlock()
	if pm.profileGeneration != nil {
		ctx = pm.profileGeneration.Context
	}
	if ctx.Err() == nil {
		handle(ctx)
	}
}

func (pm *ProcessManager) dispatchEvent(ctx context.Context, ev event.Event) {
	if !pm.profileGeneration.Accepts(ev.ProfileGenerationID) {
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

// installProfileGeneration publishes the generation of the installed process graph.
func (pm *ProcessManager) installProfileGeneration(generation *event.ProfileGeneration) {
	pm.eventMu.Lock()
	defer pm.eventMu.Unlock()
	pm.profileGeneration = generation
	pm.latestStats = process.EventStats{}
}

// retireProfileGeneration drops queued starts and joins the worker after cancellation closes admission.
func (pm *ProcessManager) retireProfileGeneration() {
	pm.eventMu.Lock()
	s := pm.starting
	pm.starting, pm.starts, pm.initialStart = nil, nil, nil
	pm.lastStart = nil
	pm.latestStats = process.EventStats{}
	pm.eventMu.Unlock()
	if s != nil {
		<-s.done
	}
}

// nextCondition accounts for pending transitions before the process state changes.
func (pm *ProcessManager) nextCondition(p process.Process) (process.Action, process.Condition) {
	var st process.State
	if s := pm.starts[p]; s != nil && (s.condition == nil || s == pm.starting || s.retryAt != 0) {
		if s.stop {
			st = process.Stopped
		} else {
			st = process.Running // Stop conditions can revoke a start before it completes.
		}
	} else {
		st = p.State()
	}
	switch st {
	case process.Created:
		return process.ActionStart, process.GetCondition(p, process.ActionStart, nil)
	case process.Stopped, process.Dead:
		return process.ActionRestart, process.GetCondition(p, process.ActionRestart, nil)
	case process.Running:
		return process.ActionStop, process.GetCondition(p, process.ActionStop, nil)
	}
	return 0, nil
}

// stopForCondition marks queued starts to skip and lets in-flight starts finish before Stop.
func (pm *ProcessManager) stopForCondition(p process.Process) {
	if s := pm.starts[p]; s != nil {
		s.stop = true
		return
	}
	p.Stop()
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

// readLatestStats reports whether it accepted a queued snapshot for the current generation.
func (pm *ProcessManager) readLatestStats() bool {
	// A plugin/process event may be selected while a newer snapshot is already
	// queued. Use that pushed value rather than evaluating an older cached state.
	select {
	case stats, ok := <-pm.statsIn:
		if ok && pm.profileGeneration.Accepts(stats.ProfileGenerationID) {
			pm.latestStats = stats
			return true
		} else if !ok {
			pm.statsIn = nil
			pm.latestStats = process.EventStats{}
		}
	default:
	}
	return false
}

// reconcileWaiting evaluates persistent conditions against the latest snapshot.
func (pm *ProcessManager) reconcileWaiting(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	pm.readLatestStats()
	pm.forEachProcess(func(p process.Process) {
		if ctx.Err() != nil {
			return
		}
		action, cond := pm.nextCondition(p)
		sc, ok := cond.(process.StateAwareCondition)
		if !ok {
			return
		}
		if action == process.ActionStop {
			if sc.MetByCurrentState(p, pm.sourceProcessUp, pm.latestStats) {
				glog.Infof("ProcessManager: %s stop condition %s satisfied by current state", p.Name(), cond)
				pm.stopForCondition(p)
			}
		} else {
			pm.queueStart(processStart{proc: p, condition: sc})
		}
	})
}

func (pm *ProcessManager) evalActions(ctx context.Context, ev event.Event) {
	if ctx.Err() != nil {
		return
	}
	// This path observes transient process/plugin events (and resets composite
	// event history). Clock readiness is evaluated only during reconciliation,
	// using snapshots pushed after clock processing.
	stats := process.EventStats{}

	pm.forEachProcess(func(p process.Process) {
		if ctx.Err() != nil {
			return
		}
		action, cond := pm.nextCondition(p)
		if cond == nil || !cond.Met(p, ev, stats) {
			if cond != nil && action != process.ActionStop {
				glog.Infof("ProcessManager: waiting to (re)start %s until %s", p.Name(), cond)
			}
			return
		}
		if action == process.ActionStop {
			glog.V(2).Infof("ProcessManager: stop condition met for %s (%s) on source=%s", p.Name(), cond, ev.Source)
			pm.stopForCondition(p)
		} else {
			pm.queueStart(processStart{proc: p})
		}
	})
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
	if ctx.Err() == nil {
		pm.queueRestart(p)
	}
}

// queueRestart delays same-tick recovery to avoid a tight loop on child launch failure.
func (pm *ProcessManager) queueRestart(p process.Process) {
	if pm.starts[p] != nil {
		return // Completion handles a death during the startup hook.
	}
	s := processStart{proc: p, restart: true}
	if tick, ok := pm.lastStart[p]; ok && tick == pm.startTick {
		s.retryAt = pm.startTick + 1 // Start may return before the child actually launches.
	}
	pm.queueStart(s)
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

func sendProcessStatusEvent(generation *event.ProfileGeneration, ch chan<- event.Event, source event.EventSource, cfgName string, clockType event.ClockType, iface string, status int64) {
	generation.Send(ch, event.ProcessStatusEvent(source, cfgName, clockType, iface, status))
}

// stopAllProcesses stops the graph concurrently and cleans up after all stops finish.
func (pm *ProcessManager) stopAllProcesses() {
	var stops sync.WaitGroup
	pm.forEachProcess(func(p process.Process) {
		stops.Go(func() {
			glog.Infof("Stopping %s", p.Name())
			stopAndWait(p)
			glog.Infof("Stopped %s", p.Name())
		})
	})
	stops.Wait()

	for _, p := range pm.process {
		if p, ok := p.(*ptpProcess); ok {
			p.depProcess = nil
			p.hasCollectedMetrics = false

			// Cleanup metrics
			deleteMetrics(p.ifaces, p.haProfile, p.name, p.configName, p.messageTag)

			if p.name == event.Synce4lProcessName && p.syncERelations != nil {
				deleteSyncEMetrics(p.name, p.configName, p.syncERelations)
			}
		}
	}
}

// Called after start admission has closed, so Wait cannot race a new start.
func stopAndWait(p process.Process) {
	if err := p.Stop(); err != nil {
		glog.Errorf("stopping %s[%s]: %v", p.Name(), p.ConfigName(), err)
	}
	switch p := p.(type) {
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
