package daemon

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clockmgr"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/hardwareconfig"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/network"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/plugin"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	ptpv2alpha1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v2alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"
)

// reconcileForTest joins starts when tests drive the handler without the event loop.
func (pm *ProcessManager) reconcileForTest(ctx context.Context) {
	pm.withActiveGeneration(ctx, func() { pm.reconcileWaiting(ctx, false) })
	pm.startWG.Wait()
}

func startDaemonUpdateLoop(t *testing.T, dn *Daemon) {
	t.Helper()
	if dn.ptpUpdate == nil {
		dn.ptpUpdate = &LinuxPTPConfUpdate{}
	}
	dn.ptpUpdate.updateCh = make(chan configUpdate, 10)
	if dn.hwconfigs == nil {
		dn.hwconfigs = &[]ptpv1.HwConfig{}
	}
	if dn.refreshNodePtpDevice == nil {
		dn.refreshNodePtpDevice = new(bool)
	}
	if dn.interfaceResolver == nil {
		dn.interfaceResolver = network.NewInterfaceResolverWithInterfaces(nil)
	}
	if dn.processManager.eventsIn == nil {
		dn.processManager.eventsIn = make(chan event.Event, 100)
	}
	if dn.processManager.eventsOut == nil {
		dn.processManager.eventsOut = make(chan event.Event, 100)
	}
	if dn.processManager.statsIn == nil {
		dn.processManager.statsIn = dn.processManager.clockMgr.StatsUpdatesCh()
	}
	oldPrefix := configPrefix
	configPrefix = t.TempDir()
	t.Cleanup(func() { configPrefix = oldPrefix })
	dn.ctx, dn.cancel = context.WithCancel(dn.ctx)
	stop, done := make(chan struct{}), make(chan struct{})
	dn.stopCh = stop
	go func() { defer close(done); dn.Run(dn.ctx) }()
	t.Cleanup(func() { close(stop); <-done })
}

func TestProfileGenerationDropsStaleWorkAndAdmitsStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		oldCtx, retire := context.WithCancel(ctx)
		defer retire()
		old := &event.ProfileGeneration{GenerationID: 1, Context: oldCtx}
		current := &event.ProfileGeneration{GenerationID: 2, Context: ctx}
		queue := make(chan event.Event, 4)
		cm := clockmgr.Init("test", queue, nil, nil, nil, nil)
		stats := make(chan process.EventStats, 1)
		pm := &ProcessManager{eventsIn: make(chan event.Event, 4), eventsOut: queue, statsIn: stats}
		pm.installProfileGeneration(old)
		pm.startEvents(oldCtx)
		pm.eventsIn <- old.Stamp(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, Reset: true})
		delayedReset := <-queue // was admitted by ProcessManager before retirement
		retire()
		pm.retireProfileGeneration()

		waiter := &stubProcess{name: "waiter", conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnSourceQualified{ConfigName: ptp4lConfig},
		}}
		dead := &stubProcess{name: event.Ts2PhcProcessName, state: process.Dead, cfgName: "ts2phc.0.config"}
		pm.process = []process.Process{waiter, dead}
		cm.SetProfileGeneration(current)
		cm.SetApplying(true)
		clk, err := clock.NewTBC(ptp4lConfig, func() int { return 37 }, &pmc.MockClient{}, "")
		require.NoError(t, err)
		require.NoError(t, cm.AddClock(clk))
		qlf, err := cm.ConfigureSourceQualification(ptp4lConfig, []string{"tr0"}, utils.QualificationConfig{
			QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 1, DisqualifiedSamples: 1}, nil)
		require.NoError(t, err)
		pm.installProfileGeneration(current)
		pm.startEvents(ctx)
		stats <- process.EventStats{ProfileGenerationID: old.ID(), SourceQualified: map[string]bool{ptp4lConfig: true}}
		pm.eventsIn <- old.Stamp(event.ProcessStatusEvent(event.TS2PHC, dead.ConfigName(), event.TBC, "", PtpProcessDown))
		synctest.Wait()
		require.Zero(t, waiter.Starts())
		require.Zero(t, dead.Starts())
		require.Empty(t, queue)

		for _, observation := range []*event.PTPSourceObservation{
			{Generation: qlf, PortRole: utils.ToPtr(parserconstants.PortRoleSlave)},
			{Generation: qlf, ServoState: "s2", Offset: 5},
		} {
			pm.eventsIn <- current.Stamp(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, IFace: "tr0", Data: observation})
			cm.ProcessEvent(<-queue)
		}
		cm.ProcessEvent(delayedReset)
		cm.ProcessEvent(old.Stamp(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig,
			Data: &event.PTPSourceObservation{Generation: qlf, SourceLost: true}}))
		stats <- <-cm.StatsUpdatesCh()
		synctest.Wait()
		require.Equal(t, 1, waiter.Starts(), "startup evidence must be accepted without replay")
	})
}

func TestHardwareUpdateWaitsForSourceLossEvenAfterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		generation := &event.ProfileGeneration{GenerationID: 1, Context: ctx}
		cm := clockmgr.Init("test", make(chan event.Event, 4), nil, nil, nil, nil)
		pm := &ProcessManager{clockMgr: cm}
		dn := &Daemon{profileGeneration: generation, cancelProfileGeneration: cancel, ctx: context.Background(), nextGenerationID: 1, processManager: pm,
			readyTracker: &ReadyTracker{}, hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
		dn.ptpUpdate = &LinuxPTPConfUpdate{rendered: renderedConfig{hardwareConfigs: []ptpv2alpha1.HardwareConfig{{}}}}
		startDaemonUpdateLoop(t, dn)
		cm.SetProfileGeneration(generation)
		pm.installProfileGeneration(generation)
		clk, err := clock.NewTBC(ptp4lConfig, func() int { return 37 }, &pmc.MockClient{}, "")
		require.NoError(t, err)
		require.NoError(t, cm.AddClock(clk))
		started, release := make(chan struct{}), make(chan struct{})
		releaseAction := sync.OnceFunc(func() { close(release) })
		defer releaseAction()
		calls := make(chan bool, 3)
		p := &ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: ptp4lConfig, profileGeneration: generation},
			dn: dn, sourceQualification: &sourceQualificationRuntime{ctx: ctx},
			pm: sourceInputPlugin(func(qualified bool) error {
				calls <- qualified
				select {
				case <-started:
				default:
					close(started)
					<-release
				}
				return nil
			}),
		}
		qlf, err := cm.ConfigureSourceQualification(ptp4lConfig, []string{"tr0"}, utils.QualificationConfig{
			QualifiedThreshold: 100, DisqualifiedThreshold: 100, QualifiedSamples: 1, DisqualifiedSamples: 1}, p.applySourceCondition)
		require.NoError(t, err)
		p.sourceQualification.generation = qlf
		pm.process = []process.Process{p}
		send := func(observation *event.PTPSourceObservation) {
			observation.Generation = qlf
			cm.ProcessEvent(generation.Stamp(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, IFace: "tr0", Data: observation}))
		}
		send(&event.PTPSourceObservation{PortRole: utils.ToPtr(parserconstants.PortRoleSlave)})
		<-started
		send(&event.PTPSourceObservation{ServoState: "s2", Offset: 5})
		send(&event.PTPSourceObservation{SourceLost: true})
		require.ErrorContains(t, dn.UpdateHardwareConfig(nil), "timed out retiring")
		require.False(t, dn.hardwareConfigManager.HasReadyHardwareConfigs())
		require.ErrorContains(t, dn.applyNodePTPProfiles(nil), "timed out retiring")
		releaseAction()
		require.NoError(t, dn.UpdateHardwareConfig(nil))
		require.Len(t, calls, 2)
		require.False(t, <-calls)
		require.False(t, <-calls, "pending source loss must finish, but the queued enable must not run")
		require.True(t, dn.hardwareConfigManager.HasReadyHardwareConfigs())
	})
}

func TestDaemonShutdownWaitsForRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stop, retiring, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(retiring) })
		defer finish()
		dn := &Daemon{ctx: ctx, ptpUpdate: &LinuxPTPConfUpdate{}, stopCh: stop, cancel: cancel, retiring: retiring,
			processManager: &ProcessManager{clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}}
		go func() { defer close(done); dn.Run(ctx) }()
		close(stop)
		synctest.Wait()
		time.Sleep(profileShutdownGrace)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("final shutdown must outlast the reload timeout")
		default:
		}
		finish()
		<-done
		require.Nil(t, dn.retiring)
	})
}

// TestShutdownCancelsAnApplyBeforeWaitingForIt covers a shutdown during startup.
func TestShutdownCancelsAnApplyBeforeWaitingForIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	stopNow := sync.OnceFunc(func() { close(stop) })
	defer stopNow()
	updates := make(chan configUpdate, 1)
	dn := &Daemon{ctx: ctx, cancel: cancel, stopCh: stop,
		ptpUpdate: &LinuxPTPConfUpdate{updateCh: updates}, readyTracker: &ReadyTracker{},
		processManager: &ProcessManager{clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}}
	// Keep Run inside applyNodePTPProfiles, as it would be during a blocking start.
	dn.applyMu.Lock()
	unlock := sync.OnceFunc(dn.applyMu.Unlock)
	defer unlock()
	done := make(chan struct{})
	go func() { defer close(done); dn.Run(ctx) }()
	updates <- configUpdate{}
	require.Eventually(t, func() bool { return len(updates) == 0 }, time.Second, time.Millisecond)
	stopNow()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Error("shutdown must cancel before the apply returns")
	}
	unlock()
	<-done
}

type blockingStopProcess struct {
	stubProcess
	entered chan struct{}
	release chan struct{}
}

type lateMetricStopProcess struct{ stubProcess }

func (p *lateMetricStopProcess) Stop() error {
	UpdateProcessStatusMetrics("late-writer", "old.config", PtpProcessDown)
	return p.stubProcess.Stop()
}

func TestRetirementClearsMetricsWrittenDuringStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	generation := &event.ProfileGeneration{GenerationID: 1, Context: ctx}
	pm := &ProcessManager{process: []process.Process{&lateMetricStopProcess{stubProcess: stubProcess{name: "stopper"}}},
		clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
	pm.installProfileGeneration(generation)
	dn := &Daemon{profileGeneration: generation, cancelProfileGeneration: cancel, processManager: pm, readyTracker: &ReadyTracker{}}
	t.Cleanup(func() { ProcessStatus.DeleteLabelValues("late-writer", NodeName, "old.config") })

	require.NoError(t, dn.retireProfile())
	require.False(t, ProcessStatus.DeleteLabelValues("late-writer", NodeName, "old.config"))
}

// Stop simulates a process whose shutdown is stuck.
func (p *blockingStopProcess) Stop() error {
	close(p.entered)
	<-p.release
	return p.stubProcess.Stop()
}

// TestRetirementStopsAllProcessesBeforeWaiting covers blocked dependents and the reload barrier.
func TestRetirementStopsAllProcessesBeforeWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		generation := &event.ProfileGeneration{GenerationID: 1, Context: ctx}
		slow := &blockingStopProcess{stubProcess: stubProcess{name: "slow"}, entered: make(chan struct{}), release: make(chan struct{})}
		release := sync.OnceFunc(func() { close(slow.release) })
		defer release()
		dependent := &stubProcess{name: "dependent"}
		other := &stubProcess{name: "other"}
		pm := &ProcessManager{process: []process.Process{dependent, slow, other},
			clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
		pm.installProfileGeneration(generation)
		dn := &Daemon{profileGeneration: generation, cancelProfileGeneration: cancel, processManager: pm, readyTracker: &ReadyTracker{}}

		dn.applyMu.Lock()
		defer dn.applyMu.Unlock()
		require.ErrorContains(t, dn.retireProfile(), "timed out retiring")
		synctest.Wait()
		select {
		case <-slow.entered:
		default:
			t.Fatal("the slow stop was not called")
		}
		require.Equal(t, 1, dependent.Stops(), "another process must not wait for the stuck stop")
		require.Equal(t, 1, other.Stops(), "other processes must also be stopped")
		require.Len(t, pm.process, 3, "a timeout must not release the old graph")
		release()
		require.NoError(t, dn.retireProfile())
		require.Equal(t, 1, slow.Stops())
		require.Empty(t, pm.process)
	})
}

// TestStartFailureRetriesOnlyOnTicker also checks that recovery leaves healthy processes running.
func TestStartFailureRetriesOnlyOnTicker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		failed := &stubProcess{name: event.Ptp4lProcessName, cfgName: ptp4lConfig, startErr: assert.AnError}
		healthy := &stubProcess{name: event.Phc2SysProcessName}
		stats := make(chan process.EventStats, 1)
		in, out := make(chan event.Event, 1), make(chan event.Event, 1)
		pm := &ProcessManager{process: []process.Process{failed, healthy}, eventsIn: in, eventsOut: out, statsIn: stats}
		require.NoError(t, pm.StartProcesses(ctx))
		require.Equal(t, 1, failed.Starts())

		stats <- process.EventStats{}
		in <- event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, Data: &event.OffsetData{Offset: 5}}
		time.Sleep(waitingProcessReconcileInterval - time.Millisecond)
		synctest.Wait()
		require.Len(t, out, 1, "telemetry still reaches the clock")
		require.Equal(t, 1, failed.Starts(), "neither events nor snapshots may retry a failed start")

		time.Sleep(time.Millisecond)
		synctest.Wait()
		require.Equal(t, 2, failed.Starts(), "a failed retry stays pending for the next tick")
		failed.mu.Lock()
		failed.startErr = nil
		failed.mu.Unlock()
		time.Sleep(2 * waitingProcessReconcileInterval)
		synctest.Wait()
		require.Equal(t, process.Running, failed.State())
		require.Equal(t, 3, failed.Starts())
		require.Equal(t, 1, healthy.Starts(), "retry must not rebuild the profile")
		require.Zero(t, healthy.Stops())
	})
}

type syncCountingProcess struct {
	stubProcess
	syncs atomic.Int32
}

// SyncInitialState counts startup hooks across recoveries.
func (p *syncCountingProcess) SyncInitialState() { p.syncs.Add(1) }

// TestReconcileTreatsFailedAndCrashedEqually recovers both kinds of dead process.
func TestReconcileTreatsFailedAndCrashedEqually(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		failed := &syncCountingProcess{stubProcess: stubProcess{name: "failed", startErr: assert.AnError}}
		crashed := &syncCountingProcess{stubProcess: stubProcess{name: "crashed", state: process.Dead}}
		updates := make(chan process.EventStats, 1)
		pm := &ProcessManager{process: []process.Process{failed, crashed}, statsIn: updates}
		require.NoError(t, pm.StartProcesses(ctx))
		require.Equal(t, process.Dead, failed.State())
		failed.mu.Lock()
		failed.startErr = nil
		failed.mu.Unlock()
		updates <- process.EventStats{}
		synctest.Wait()
		require.Equal(t, 1, failed.Starts(), "snapshots must not trigger a restart")
		require.Zero(t, crashed.Starts())
		time.Sleep(waitingProcessReconcileInterval)
		synctest.Wait()
		require.Equal(t, 2, failed.Starts())
		require.Equal(t, 1, crashed.Starts())
		require.Equal(t, int32(1), failed.syncs.Load())
		require.Equal(t, int32(1), crashed.syncs.Load())
	})
}

// TestStopPreventsDeadProcessRecovery preserves the requested stop across reconciliation.
func TestStopPreventsDeadProcessRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &stubProcess{name: "waiter", state: process.Dead, conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: "start"},
			process.ActionStop:  process.OnPluginEvent{EventName: "stop"},
		}}
		in, out := make(chan event.Event, 1), make(chan event.Event, 2)
		pm := &ProcessManager{process: []process.Process{p}, eventsIn: in, eventsOut: out}
		pm.startEvents(ctx)
		in <- event.PluginEvent("plugin", "stop")
		synctest.Wait()
		require.Equal(t, process.Stopped, p.State())
		time.Sleep(2 * waitingProcessReconcileInterval)
		synctest.Wait()
		require.Zero(t, p.Starts())
		in <- event.PluginEvent("plugin", "start")
		synctest.Wait()
		require.Equal(t, 1, p.Starts())
	})
}

// TestReconcileDeadRespectsReadiness avoids restarting against a degraded source.
func TestReconcileDeadRespectsReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &stubProcess{name: "waiter", state: process.Dead, conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnSourceQualified{ConfigName: ptp4lConfig},
		}}
		updates := make(chan process.EventStats, 1)
		pm := &ProcessManager{process: []process.Process{p}, statsIn: updates}
		pm.startEvents(ctx)
		updates <- process.EventStats{SourceQualified: map[string]bool{ptp4lConfig: false}}
		time.Sleep(waitingProcessReconcileInterval)
		synctest.Wait()
		require.Zero(t, p.Starts())
		updates <- process.EventStats{SourceQualified: map[string]bool{ptp4lConfig: true}}
		synctest.Wait()
		require.Zero(t, p.Starts(), "snapshots do not restart dead processes")
		time.Sleep(waitingProcessReconcileInterval)
		synctest.Wait()
		require.Equal(t, 1, p.Starts())
	})
}

// TestHardwareUpdateWaitsForInitialStart prevents hardware updates from overlapping startup.
func TestHardwareUpdateWaitsForInitialStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		generationCtx, cancelGeneration := context.WithCancel(ctx)
		defer cancelGeneration()
		generation := &event.ProfileGeneration{GenerationID: 1, Context: generationCtx}
		failed := &stubProcess{name: event.Ptp4lProcessName, startErr: assert.AnError}
		active := &blockedSyncProcess{stubProcess: stubProcess{name: event.DpllProcessName},
			entered: make(chan struct{}), release: make(chan struct{})}
		queued := &stubProcess{name: "queued"}
		finish := sync.OnceFunc(func() { close(active.release) })
		defer finish()
		pm := &ProcessManager{process: []process.Process{failed, active, queued},
			clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
		pm.installProfileGeneration(generation)
		dn := &Daemon{ctx: ctx, profileGeneration: generation, cancelProfileGeneration: cancelGeneration,
			processManager: pm, readyTracker: &ReadyTracker{}, hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
		dn.ptpUpdate = &LinuxPTPConfUpdate{rendered: renderedConfig{hardwareConfigs: []ptpv2alpha1.HardwareConfig{{}}}}
		startDaemonUpdateLoop(t, dn)
		started := make(chan error, 1)
		go func() {
			dn.applyMu.Lock()
			defer dn.applyMu.Unlock()
			started <- pm.StartProcesses(generationCtx)
		}()
		<-active.entered
		updated := make(chan error, 1)
		go func() { updated <- dn.UpdateHardwareConfig(nil) }()
		<-generationCtx.Done()
		require.Zero(t, active.Stops(), "the hardware update waits for the startup hook")
		select {
		case err := <-updated:
			t.Fatalf("hardware update finished during startup: %v", err)
		default:
		}
		finish()
		require.ErrorIs(t, <-started, context.Canceled)
		require.NoError(t, <-updated)
		require.Equal(t, 1, active.Stops())
		require.Equal(t, 1, failed.Starts())
		require.Zero(t, queued.Starts(), "cancellation prevents later initial starts")
	})
}

func TestHardwareUpdateReturnsBeforeProfileStartupFinishes(t *testing.T) {
	hardwareconfig.SetupMockDpllPinsForTestsWithData(nil)
	t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var blockFirst sync.Once
	cm := clockmgr.Init("test", make(chan event.Event, 10), nil, nil, nil, nil)
	dn := &Daemon{ctx: context.Background(), processManager: &ProcessManager{clockMgr: cm}, readyTracker: &ReadyTracker{},
		ptpUpdate: &LinuxPTPConfUpdate{rendered: renderedConfig{profiles: []ptpv1.PtpProfile{{
			Name: utils.ToPtr("policy_gm"), Ptp4lOpts: utils.ToPtr(""), PtpSettings: map[string]string{"clockType": TGM},
		}}}}, hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil),
		pluginManager: plugin.PluginManager{Plugins: map[string]*plugin.Plugin{"test": {
			RunsWithHardwareConfig: true,
			OnPTPConfigChange: func(_ *interface{}, _ *ptpv1.PtpProfile) error {
				blockFirst.Do(func() { close(entered); <-release })
				return nil
			},
		}}}}
	startDaemonUpdateLoop(t, dn)
	hw := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{
		RelatedPtpProfileName: "gm", Profile: ptpv2alpha1.HardwareProfile{ClockChain: &ptpv2alpha1.ClockChain{}},
	}}
	first := make(chan error, 1)
	go func() { first <- dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("profile startup did not begin")
	}
	select {
	case err := <-first:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("hardware publication must not wait for profile startup")
	}
	dn.generationMu.Lock()
	generation := dn.profileGeneration
	dn.generationMu.Unlock()
	second := make(chan error, 1)
	go func() { second <- dn.UpdateHardwareConfig(nil) }()
	select {
	case <-generation.Context.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a later hardware update must cancel the in-flight profile")
	}
	finish()
	require.NoError(t, <-second)
}

// TestHardwareUpdateCancelsPendingApply covers an update before the new generation exists.
func TestHardwareUpdateCancelsPendingApply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oldCtx, cancelOld := context.WithCancel(ctx)
	defer cancelOld()
	old := &event.ProfileGeneration{GenerationID: 1, Context: oldCtx}
	retiring := make(chan struct{})
	finishRetirement := sync.OnceFunc(func() { close(retiring) })
	defer finishRetirement()
	pm := &ProcessManager{clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
	hwconfigs := []ptpv1.HwConfig{}
	refresh := false
	dn := &Daemon{ctx: ctx, profileGeneration: old, cancelProfileGeneration: cancelOld, retiring: retiring,
		processManager: pm, readyTracker: &ReadyTracker{},
		ptpUpdate: &LinuxPTPConfUpdate{rendered: renderedConfig{hardwareConfigs: []ptpv2alpha1.HardwareConfig{{}}}}, hwconfigs: &hwconfigs,
		refreshNodePtpDevice: &refresh, interfaceResolver: network.NewInterfaceResolverWithInterfaces(nil),
		hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
	startDaemonUpdateLoop(t, dn)
	applied := make(chan error, 1)
	go func() { applied <- dn.applyNodePTPProfiles(nil) }()
	require.Eventually(t, pm.clockMgr.IsApplying, time.Second, time.Millisecond)
	updated := make(chan error, 1)
	go func() { updated <- dn.UpdateHardwareConfig(nil) }()
	select {
	case <-oldCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("hardware update did not cancel the old generation")
	}
	finishRetirement()
	applyErr, updateErr := <-applied, <-updated
	require.ErrorIs(t, applyErr, context.Canceled)
	require.NoError(t, updateErr)
	dn.applyMu.Lock()
	refreshed, generationID := refresh, dn.profileGeneration.ID()
	dn.applyMu.Unlock()
	require.True(t, refreshed, "the replacement generation must be applied")
	require.Equal(t, uint64(2), generationID)
}

func TestHardwareUpdateCancelsRemainingProfiles(t *testing.T) {
	for _, ha := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "HA members"}[ha], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			t.Setenv("PATH", t.TempDir())
			hardwareconfig.SetupMockDpllPinsForTestsWithData(nil)
			t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
			profiles := []ptpv1.PtpProfile{
				{Name: utils.ToPtr("a"), Ptp4lOpts: utils.ToPtr(""), PtpSettings: map[string]string{clockTypeSetting: TGM}},
				{Name: utils.ToPtr("b"), Ptp4lOpts: utils.ToPtr(""), PtpSettings: map[string]string{clockTypeSetting: TGM}},
			}
			if ha {
				profiles = append(profiles, ptpv1.PtpProfile{Name: utils.ToPtr("ha"),
					Ptp4lOpts: utils.ToPtr(""), PtpSettings: map[string]string{PTP_HA_IDENTIFIER: "a,b"}, Phc2sysOpts: utils.ToPtr("-a -r")})
			}
			entered, release := make(chan struct{}), make(chan struct{})
			finish := sync.OnceFunc(func() { close(release) })
			defer finish()
			calls := make(chan string, len(profiles)+1)
			var blockFirst sync.Once
			pm := &ProcessManager{clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
			hwconfigs := []ptpv1.HwConfig{}
			refresh := false
			oldHardware := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{
				Profile: ptpv2alpha1.HardwareProfile{ClockChain: &ptpv2alpha1.ClockChain{}},
			}}
			dn := &Daemon{ctx: ctx, processManager: pm, readyTracker: &ReadyTracker{},
				ptpUpdate: &LinuxPTPConfUpdate{rendered: renderedConfig{profiles: profiles, hardwareConfigs: []ptpv2alpha1.HardwareConfig{oldHardware}}}, hwconfigs: &hwconfigs,
				refreshNodePtpDevice: &refresh, interfaceResolver: network.NewInterfaceResolverWithInterfaces(nil),
				hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil),
				pluginManager: plugin.PluginManager{Plugins: map[string]*plugin.Plugin{
					"test": {OnPTPConfigChange: func(_ *interface{}, p *ptpv1.PtpProfile) error {
						calls <- *p.Name
						if *p.Name == "a" {
							blockFirst.Do(func() {
								close(entered)
								<-release
							})
						}
						return nil
					}},
				}}}
			startDaemonUpdateLoop(t, dn)
			applied := make(chan error, 1)
			go func() { applied <- dn.applyNodePTPProfiles(nil) }()
			<-entered
			dn.generationMu.Lock()
			generation := dn.profileGeneration
			dn.generationMu.Unlock()
			updated := make(chan error, 1)
			go func() { updated <- dn.UpdateHardwareConfig(nil) }()
			<-generation.Context.Done()
			select {
			case <-updated:
				t.Fatal("hardware update must wait for the active hook")
			default:
			}
			finish()
			applyErr, updateErr := <-applied, <-updated
			require.ErrorIs(t, applyErr, context.Canceled)
			require.NoError(t, updateErr)
			require.Equal(t, "a", <-calls)
			require.Equal(t, "a", <-calls, "the next generation must restart from the first profile")
			require.Equal(t, "b", <-calls)
			if ha {
				require.Equal(t, "ha", <-calls)
			}
			require.Empty(t, calls)
		})
	}
}

type stopEventProcess struct {
	stubProcess
	events     chan<- event.Event
	generation *event.ProfileGeneration
}

// Stop emits one last event before the old process exits.
func (p *stopEventProcess) Stop() error {
	p.events <- p.generation.Stamp(event.Event{Source: event.PTP4l, Data: &event.OffsetData{Offset: 5}})
	return p.stubProcess.Stop()
}

// TestRetirementDrainsOldEvents checks that the next loop receives only its own events.
func TestRetirementDrainsOldEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		oldCtx, retire := context.WithCancel(ctx)
		defer retire()
		old := &event.ProfileGeneration{GenerationID: 1, Context: oldCtx}
		in, out := make(chan event.Event, 3), make(chan event.Event)
		producer := &stopEventProcess{stubProcess: stubProcess{name: "old"}, events: in, generation: old}
		pm := &ProcessManager{process: []process.Process{producer}, eventsIn: in, eventsOut: out,
			clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
		pm.installProfileGeneration(old)
		pm.startEvents(oldCtx)
		in <- old.Stamp(event.Event{Source: event.PTP4l, Data: &event.OffsetData{Offset: 1}})
		synctest.Wait()
		in <- old.Stamp(event.Event{Source: event.PTP4l, Data: &event.OffsetData{Offset: 2}})
		in <- old.Stamp(event.Event{Source: event.PTP4l, Data: &event.OffsetData{Offset: 3}})
		dn := &Daemon{profileGeneration: old, cancelProfileGeneration: retire, processManager: pm, readyTracker: &ReadyTracker{}}
		dn.applyMu.Lock()
		require.NoError(t, dn.retireProfile())
		dn.applyMu.Unlock()
		require.Empty(t, in)
		current := &event.ProfileGeneration{GenerationID: 2, Context: ctx}
		pm.installProfileGeneration(current)
		pm.startEvents(ctx)
		in <- current.Stamp(event.Event{Source: event.PTP4l, Data: &event.OffsetData{Offset: 4}})
		received := <-out
		require.Equal(t, current.ID(), received.ProfileGenerationID)
		require.Equal(t, int64(4), received.Data.(*event.OffsetData).Offset)
	})
}

// TestRetirementWaitsForEventLoop keeps the old graph until its loop exits.
func TestRetirementWaitsForEventLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		loopDone, release := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		go func() { <-release; close(loopDone) }()
		old := &event.ProfileGeneration{GenerationID: 1, Context: ctx}
		p := &stubProcess{name: "old"}
		pm := &ProcessManager{process: []process.Process{p}, eventsDone: loopDone,
			clockMgr: clockmgr.Init("test", nil, nil, nil, nil, nil)}
		dn := &Daemon{profileGeneration: old, cancelProfileGeneration: cancel, processManager: pm, readyTracker: &ReadyTracker{}}
		dn.applyMu.Lock()
		defer dn.applyMu.Unlock()
		require.ErrorContains(t, dn.retireProfile(), "timed out retiring")
		require.Zero(t, p.Stops())
		finish()
		require.NoError(t, dn.retireProfile())
		require.Equal(t, 1, p.Stops())
	})
}

func TestFailedHardwareUpdateRetriesThroughSharedApply(t *testing.T) {
	hardwareconfig.SetupMockDpllPinsForTestsWithError(assert.AnError)
	t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
	cm := clockmgr.Init("test", make(chan event.Event), nil, nil, nil, nil)
	dn := &Daemon{ctx: context.Background(), processManager: &ProcessManager{clockMgr: cm}, readyTracker: &ReadyTracker{},
		ptpUpdate: &LinuxPTPConfUpdate{rendered: renderedConfig{profiles: []ptpv1.PtpProfile{{
			Name: utils.ToPtr("policy_gm"), Ptp4lOpts: utils.ToPtr(""), PtpSettings: map[string]string{"clockType": TGM},
		}}}}, interfaceResolver: network.NewInterfaceResolverWithInterfaces(nil),
		hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
	startDaemonUpdateLoop(t, dn)
	hw := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{
		RelatedPtpProfileName: "gm", Profile: ptpv2alpha1.HardwareProfile{ClockChain: &ptpv2alpha1.ClockChain{}},
	}}
	require.ErrorContains(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}), "failed to get DPLL pins")
	require.True(t, dn.applyPreparationFailed.Load())
	require.Equal(t, uint64(1), dn.nextGenerationID)
	hardwareconfig.SetupMockDpllPinsForTestsWithData(nil)
	require.NoError(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}))
	require.Len(t, dn.GetCurrentHardwareConfigs(), 1)
	require.False(t, dn.applyPreparationFailed.Load())
	require.NoError(t, dn.UpdateHardwareConfig(nil))
	require.False(t, dn.applyPreparationFailed.Load())
}

func TestProfileTriggeredHardwareFailureRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ready atomic.Bool
		getPins := hardwareconfig.CreateMockDpllPinsGetter(nil, nil)
		hardwareconfig.SetDpllPinsGetter(func() (*hardwareconfig.PinCache, error) {
			if !ready.Load() {
				return nil, assert.AnError
			}
			return getPins()
		})
		t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
		cm := clockmgr.Init("test", make(chan event.Event, 10), nil, nil, nil, nil)
		dn := &Daemon{ctx: context.Background(), processManager: &ProcessManager{clockMgr: cm}, readyTracker: &ReadyTracker{},
			hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
		startDaemonUpdateLoop(t, dn)
		hw := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{
			RelatedPtpProfileName: "gm", Profile: ptpv2alpha1.HardwareProfile{ClockChain: &ptpv2alpha1.ClockChain{}},
		}}
		require.NoError(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}))
		require.NoError(t, dn.ptpUpdate.UpdateConfig([]byte(`[{"name":"policy_gm","ptp4lOpts":"","ptpSettings":{"clockType":"T-GM"}}]`), false))
		synctest.Wait()
		require.True(t, dn.applyPreparationFailed.Load())
		require.Empty(t, dn.GetCurrentHardwareConfigs())
		dn.applyMu.Lock()
		unlock := sync.OnceFunc(dn.applyMu.Unlock)
		defer unlock()
		require.NoError(t, dn.ptpUpdate.UpdateConfig(
			[]byte(`[{"name":"policy_gm","ptp4lOpts":"","ptpSettings":{"clockType":"T-GM","marker":"changed"}}]`), false))
		requested := make(chan struct{})
		dn.generationMu.Lock()
		cancelGeneration := dn.cancelProfileGeneration
		dn.cancelProfileGeneration = sync.OnceFunc(func() { cancelGeneration(); close(requested) })
		dn.generationMu.Unlock()
		updated := make(chan error, 1)
		go func() { updated <- dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}) }()
		<-requested
		unlock()
		require.ErrorContains(t, <-updated, "failed to get DPLL pins")

		ready.Store(true)
		time.Sleep(configApplyRetryDelay)
		synctest.Wait()
		require.False(t, dn.applyPreparationFailed.Load())
		require.Len(t, dn.GetCurrentHardwareConfigs(), 1)
	})
}

func TestInvalidProfileKeepsPendingHardwareRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ready atomic.Bool
		getPins := hardwareconfig.CreateMockDpllPinsGetter(nil, nil)
		hardwareconfig.SetDpllPinsGetter(func() (*hardwareconfig.PinCache, error) {
			if !ready.Load() {
				return nil, assert.AnError
			}
			return getPins()
		})
		t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
		cm := clockmgr.Init("test", make(chan event.Event, 10), nil, nil, nil, nil)
		dn := &Daemon{ctx: context.Background(), processManager: &ProcessManager{clockMgr: cm}, readyTracker: &ReadyTracker{},
			hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
		startDaemonUpdateLoop(t, dn)
		hw := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{
			RelatedPtpProfileName: "gm", Profile: ptpv2alpha1.HardwareProfile{ClockChain: &ptpv2alpha1.ClockChain{}},
		}}
		valid := []byte(`[{"name":"policy_gm","ptp4lOpts":"","ptpSettings":{"clockType":"T-GM"}}]`)
		require.NoError(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}))
		require.NoError(t, dn.ptpUpdate.UpdateConfig(valid, false))
		synctest.Wait()
		require.True(t, dn.applyPreparationFailed.Load())

		invalid := []byte(`[{"name":"policy_gm","ptpSettings":{"controllingProfile":"control"}},{"name":"policy_two","ptpSettings":{"controllingProfile":"control"}},{"name":"control"}]`)
		require.NoError(t, dn.ptpUpdate.UpdateConfig(invalid, false))
		synctest.Wait()
		require.True(t, dn.applyPreparationFailed.Load())
		require.ErrorContains(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}), "multiple profiles")

		ready.Store(true)
		require.NoError(t, dn.ptpUpdate.UpdateConfig(valid, false))
		synctest.Wait()
		require.False(t, dn.applyPreparationFailed.Load())
		require.Len(t, dn.GetCurrentHardwareConfigs(), 1)
	})
}

func TestProfileStartupFailureDoesNotRepeatHardwareInitialization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hardwareconfig.SetupMockDpllPinsForTestsWithData(nil)
		t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
		var attempts atomic.Int32
		cm := clockmgr.Init("test", make(chan event.Event, 10), nil, nil, nil, nil)
		dn := &Daemon{ctx: context.Background(), processManager: &ProcessManager{clockMgr: cm}, readyTracker: &ReadyTracker{},
			ptpUpdate: &LinuxPTPConfUpdate{rendered: renderedConfig{profiles: []ptpv1.PtpProfile{{
				Name: utils.ToPtr("policy_gm"), Ptp4lOpts: utils.ToPtr(""), Ptp4lConf: utils.ToPtr("[invalid"),
			}}}}, hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil),
			pluginManager: plugin.PluginManager{Plugins: map[string]*plugin.Plugin{"test": {
				RunsWithHardwareConfig: true,
				OnPTPConfigChange: func(_ *interface{}, _ *ptpv1.PtpProfile) error {
					attempts.Add(1)
					return nil
				},
			}}}}
		startDaemonUpdateLoop(t, dn)
		hw := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{
			RelatedPtpProfileName: "gm", Profile: ptpv2alpha1.HardwareProfile{ClockChain: &ptpv2alpha1.ClockChain{}},
		}}
		require.NoError(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}))
		synctest.Wait()
		require.False(t, dn.applyPreparationFailed.Load())
		require.Equal(t, int32(1), attempts.Load())
		require.NoError(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}))
		time.Sleep(2 * configApplyRetryDelay)
		synctest.Wait()
		require.Equal(t, int32(1), attempts.Load())
	})
}

func TestProfileRemovalClearsAssociatedHardwareConfig(t *testing.T) {
	hardwareconfig.SetupMockDpllPinsForTestsWithData(nil)
	t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
	cm := clockmgr.Init("test", make(chan event.Event), nil, nil, nil, nil)
	hwconfigs := []ptpv1.HwConfig{}
	refresh := false
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	oldPrefix := configPrefix
	configPrefix = t.TempDir()
	t.Cleanup(func() { configPrefix = oldPrefix })
	dn := &Daemon{ctx: ctx, processManager: &ProcessManager{clockMgr: cm}, readyTracker: &ReadyTracker{},
		ptpUpdate:             &LinuxPTPConfUpdate{updateCh: make(chan configUpdate, 1), rendered: renderedConfig{profiles: []ptpv1.PtpProfile{{Name: utils.ToPtr("policy_gm")}}}},
		hwconfigs:             &hwconfigs,
		refreshNodePtpDevice:  &refresh,
		interfaceResolver:     network.NewInterfaceResolverWithInterfaces(nil),
		hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
	hw := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{
		RelatedPtpProfileName: "gm",
		Profile:               ptpv2alpha1.HardwareProfile{ClockChain: &ptpv2alpha1.ClockChain{}},
	}}
	require.True(t, dn.ptpUpdate.setHardwareConfigs([]ptpv2alpha1.HardwareConfig{hw}))
	require.NoError(t, dn.hardwareConfigManager.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw}))
	require.Len(t, dn.GetCurrentHardwareConfigs(), 1)

	require.NoError(t, dn.ptpUpdate.UpdateConfig([]byte("[]"), false))
	require.NoError(t, dn.applyNodePTPProfiles(nil))
	require.Empty(t, dn.GetCurrentHardwareConfigs())
}

func TestRenderedConfigTracksBothInputs(t *testing.T) {
	for _, hardwareFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "hardware first", false: "profiles first"}[hardwareFirst], func(t *testing.T) {
			update := &LinuxPTPConfUpdate{updateCh: make(chan configUpdate, 10)}
			hwA := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{
				RelatedPtpProfileName: "a", Profile: ptpv2alpha1.HardwareProfile{Name: utils.ToPtr("hardware-profile-a")},
			}}
			hwA.Name = "hardware-a"
			hwB := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{RelatedPtpProfileName: "b"}}
			hwB.Name = "hardware-b"
			unrelated := ptpv2alpha1.HardwareConfig{}
			unrelated.Name = "unrelated"
			configs := []ptpv2alpha1.HardwareConfig{hwB, unrelated, hwA}
			profileA := []byte(`[{"name":"policy_a","ptpSettings":{"marker":"original"}}]`)

			if hardwareFirst {
				require.False(t, update.setHardwareConfigs(configs))
				require.Empty(t, update.snapshot().hardwareConfigs)
			}
			require.NoError(t, update.UpdateConfig(profileA, false))
			if !hardwareFirst {
				require.True(t, update.setHardwareConfigs(configs))
			}
			require.Len(t, update.updateCh, 1)
			require.NoError(t, update.UpdateConfig(profileA, false))
			require.Len(t, update.updateCh, 1, "unchanged profiles must not reapply")
			require.NoError(t, update.UpdateConfig(profileA, true))
			require.Len(t, update.updateCh, 2, "security changes must force a reapply")
			require.Error(t, update.UpdateConfig([]byte("{broken"), false))
			require.Len(t, update.updateCh, 2)
			snapshot := update.snapshot()
			require.Len(t, snapshot.profiles, 1)
			require.Len(t, snapshot.hardwareConfigs, 1)
			require.Equal(t, "hardware-a", snapshot.hardwareConfigs[0].Name)
			snapshot.profiles[0].PtpSettings["marker"] = "mutated"
			*snapshot.hardwareConfigs[0].Spec.Profile.Name = "mutated"
			*configs[2].Spec.Profile.Name = "caller mutation"
			snapshot = update.snapshot()
			require.Equal(t, "original", snapshot.profiles[0].PtpSettings["marker"])
			require.Equal(t, "hardware-profile-a", *snapshot.hardwareConfigs[0].Spec.Profile.Name)
			*configs[2].Spec.Profile.Name = "hardware-profile-a"

			configs[2].Status.Sources = []ptpv2alpha1.SourceStatus{{Name: "GNSS"}}
			configs[2].ResourceVersion = "42"
			configs[1].Spec.RelatedPtpProfileName = "not-selected"
			require.False(t, update.setHardwareConfigs([]ptpv2alpha1.HardwareConfig{configs[2], configs[0], configs[1]}),
				"status, order, and unrelated hardware must not restart PTP")
			require.Equal(t, "GNSS", update.snapshot().hardwareConfigs[0].Status.Sources[0].Name)
			configs[2].Spec.Profile.Description = utils.ToPtr("changed")
			require.True(t, update.setHardwareConfigs(configs), "a selected hardware spec change must reapply")
			require.NoError(t, update.UpdateConfig([]byte(`{"name":"policy_a","interface":"eth0"}`), false))
			require.Equal(t, "hardware-a", update.snapshot().hardwareConfigs[0].Name)

			require.NoError(t, update.UpdateConfig([]byte(`[{"name":"policy_b"}]`), false))
			require.Equal(t, "hardware-b", update.snapshot().hardwareConfigs[0].Name)
			require.NoError(t, update.UpdateConfig([]byte(`[{"name":"policy_b"},{"name":"policy_a"}]`), false))
			selected := update.snapshot().hardwareConfigs
			require.Len(t, selected, 2)
			require.Equal(t, "hardware-a", selected[0].Name)
			require.Equal(t, "hardware-b", selected[1].Name)
			require.True(t, update.setHardwareConfigs([]ptpv2alpha1.HardwareConfig{hwB}))
			require.Equal(t, "hardware-b", update.snapshot().hardwareConfigs[0].Name)
			require.NoError(t, update.UpdateConfig([]byte("[]"), false))
			require.Empty(t, update.snapshot().hardwareConfigs)
		})
	}
}

func TestRenderedConfigSnapshotIsConsistentDuringUpdates(t *testing.T) {
	update := &LinuxPTPConfUpdate{updateCh: make(chan configUpdate, 200)}
	hwA := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{RelatedPtpProfileName: "a"}}
	hwB := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{RelatedPtpProfileName: "b"}}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 100 {
			_ = update.UpdateConfig([]byte(`[{"name":"policy_a"}]`), false)
			_ = update.UpdateConfig([]byte(`[{"name":"policy_b"}]`), false)
		}
	}()
	go func() {
		defer wg.Done()
		for range 100 {
			update.setHardwareConfigs([]ptpv2alpha1.HardwareConfig{hwA})
			update.setHardwareConfigs([]ptpv2alpha1.HardwareConfig{hwB})
		}
	}()
	defer wg.Wait()
	for range 200 {
		snapshot := update.snapshot()
		for _, hw := range snapshot.hardwareConfigs {
			require.Len(t, snapshot.profiles, 1)
			require.True(t, hardwareconfig.ProfileNamesMatch(*snapshot.profiles[0].Name, hw.Spec.RelatedPtpProfileName))
		}
	}
}

func TestProfileAndHardwareUpdatesUseSameApply(t *testing.T) {
	type observation struct {
		marker   string
		hardware string
	}
	for _, hardwareFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "hardware first", false: "profiles first"}[hardwareFirst], func(t *testing.T) {
			var resolutions atomic.Int32
			getPins := hardwareconfig.CreateMockDpllPinsGetter(nil, nil)
			hardwareconfig.SetDpllPinsGetter(func() (*hardwareconfig.PinCache, error) {
				resolutions.Add(1)
				return getPins()
			})
			t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)

			cm := clockmgr.Init("test", make(chan event.Event, 10), nil, nil, nil, nil)
			dn := &Daemon{ctx: context.Background(), processManager: &ProcessManager{clockMgr: cm},
				readyTracker: &ReadyTracker{}, hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
			observed := make(chan observation, 10)
			dn.pluginManager.Plugins = map[string]*plugin.Plugin{"test": {
				RunsWithHardwareConfig: true,
				OnPTPConfigChange: func(_ *interface{}, profile *ptpv1.PtpProfile) error {
					result := observation{marker: profile.PtpSettings["marker"]}
					if configs := dn.GetCurrentHardwareConfigs(); len(configs) > 0 {
						result.hardware = configs[0].Name
					}
					observed <- result
					return nil
				},
			}}
			startDaemonUpdateLoop(t, dn)
			next := func() observation {
				t.Helper()
				select {
				case result := <-observed:
					return result
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for profile apply")
					return observation{}
				}
			}
			hw := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{
				RelatedPtpProfileName: "gm", Profile: ptpv2alpha1.HardwareProfile{
					ClockType: utils.ToPtr(hardwareconfig.ClockTypeTGM), ClockChain: &ptpv2alpha1.ClockChain{},
				},
			}}
			hw.Name = "hardware-gm"
			other := *hw.DeepCopy()
			other.Name = "hardware-other"
			other.Spec.RelatedPtpProfileName = "other"
			firstProfile := []byte(`[{"name":"policy_gm","ptp4lOpts":"","ptpSettings":{"clockType":"T-GM","marker":"one"}}]`)

			if hardwareFirst {
				require.NoError(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw, other}))
			}
			require.NoError(t, dn.ptpUpdate.UpdateConfig(firstProfile, false))
			first := next()
			if hardwareFirst {
				require.Equal(t, observation{"one", "hardware-gm"}, first)
			} else {
				require.Equal(t, observation{"one", ""}, first)
				require.NoError(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw, other}))
				require.Equal(t, observation{"one", "hardware-gm"}, next())
			}
			require.Equal(t, int32(1), resolutions.Load())

			require.NoError(t, dn.ptpUpdate.UpdateConfig(
				[]byte(`[{"name":"policy_gm","ptp4lOpts":"","ptpSettings":{"clockType":"T-GM","marker":"two"}}]`), false))
			require.Equal(t, observation{"two", "hardware-gm"}, next())
			require.Equal(t, int32(2), resolutions.Load(), "a profile-only edit must re-resolve hardware")
			dn.applyMu.Lock()
			generation := dn.nextGenerationID
			dn.applyMu.Unlock()
			statusOnly := *hw.DeepCopy()
			statusOnly.Status.Sources = []ptpv2alpha1.SourceStatus{{Name: "GNSS"}}
			require.NoError(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{statusOnly, other}))
			require.Equal(t, int32(2), resolutions.Load(), "status changes must not reapply hardware")
			dn.applyMu.Lock()
			unchangedGeneration := dn.nextGenerationID
			dn.applyMu.Unlock()
			require.Equal(t, generation, unchangedGeneration)
			require.Empty(t, observed)

			require.NoError(t, dn.UpdateHardwareConfig(nil))
			require.Equal(t, observation{"two", ""}, next())
			require.Empty(t, dn.GetCurrentHardwareConfigs())
			require.NoError(t, dn.UpdateHardwareConfig([]ptpv2alpha1.HardwareConfig{hw, other}))
			require.Equal(t, observation{"two", "hardware-gm"}, next())
			require.NoError(t, dn.ptpUpdate.UpdateConfig(
				[]byte(`[{"name":"policy_other","ptp4lOpts":"","ptpSettings":{"clockType":"T-GM","marker":"other"}}]`), false))
			require.Equal(t, observation{"other", "hardware-other"}, next())
			require.NoError(t, dn.ptpUpdate.UpdateConfig([]byte("[]"), false))
			require.Eventually(t, func() bool { return len(dn.GetCurrentHardwareConfigs()) == 0 }, 5*time.Second, time.Millisecond)
		})
	}
}

func TestProfileEditReresolvesHardwarePorts(t *testing.T) {
	getPins, err := createMockDpllPinsGetterFromFile("testdata/perla2-pins.json")
	require.NoError(t, err)
	hardwareconfig.SetDpllPinsGetter(getPins)
	hardwareconfig.SetupMockPtpDeviceResolver()
	t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
	t.Cleanup(hardwareconfig.TeardownMockPtpDeviceResolver)
	commands := hardwareconfig.NewMockCommandExecutor()
	commands.SetResponse("ethtool", []string{"-i", "eno5"}, "driver: ice\nbus-info: 0000:51:00.0")
	hardwareconfig.SetCommandExecutor(commands)
	t.Cleanup(hardwareconfig.ResetCommandExecutor)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	oldPrefix := configPrefix
	configPrefix = t.TempDir()
	t.Cleanup(func() { configPrefix = oldPrefix })
	cm := clockmgr.Init("test", make(chan event.Event, 10), nil, nil, nil, nil)
	dn := &Daemon{ctx: ctx, processManager: &ProcessManager{clockMgr: cm}, readyTracker: &ReadyTracker{},
		ptpUpdate: &LinuxPTPConfUpdate{updateCh: make(chan configUpdate, 2)}, hwconfigs: &[]ptpv1.HwConfig{},
		refreshNodePtpDevice: new(bool), interfaceResolver: network.NewInterfaceResolverWithInterfaces(nil),
		hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(fake.NewClientset(), "", nil)}
	hw := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{
		RelatedPtpProfileName: "tr", Profile: ptpv2alpha1.HardwareProfile{
			ClockType: utils.ToPtr(hardwareconfig.ClockTypeTBC),
			ClockChain: &ptpv2alpha1.ClockChain{Structure: []ptpv2alpha1.Subsystem{{
				Name: "leader", HardwareSpecificDefinitions: "intel/e825",
				DPLL: ptpv2alpha1.DPLL{NetworkInterface: "eno5", PhaseInputs: map[string]ptpv2alpha1.PinConfig{"GNR-D_SDP0": {}}},
			}}},
		},
	}}
	hw.Name = "hardware-tr"
	require.False(t, dn.ptpUpdate.setHardwareConfigs([]ptpv2alpha1.HardwareConfig{hw}))
	// An HA profile without members resolves hardware without executing pin commands.
	for _, tc := range []struct {
		profile string
		port    string
	}{
		{`[{"name":"policy_tr","ptp4lOpts":"","ptp4lConf":"[eno2]\nmasterOnly 0\n","phc2sysOpts":"-a","ptpSettings":{"haProfiles":"missing"}}]`, "eno2"},
		{`[{"name":"policy_tr","ptp4lOpts":"","ptp4lConf":"[eno3]\nmasterOnly 0\n","phc2sysOpts":"-a","ptpSettings":{"haProfiles":"missing"}}]`, "eno3"},
	} {
		require.NoError(t, dn.ptpUpdate.UpdateConfig([]byte(tc.profile), false))
		require.NoError(t, dn.applyNodePTPProfiles(nil))
		configs := dn.GetCurrentHardwareConfigs()
		require.Len(t, configs, 1)
		require.Equal(t, []string{tc.port}, configs[0].Spec.Profile.ClockChain.Structure[0].Ethernet[0].Ports)
	}
}

func TestHardwareConfigResolvesDesiredProfileBeforeFirstApply(t *testing.T) {
	hardwareconfig.SetupMockDpllPinsForTestsWithData(nil)
	t.Cleanup(hardwareconfig.TeardownMockDpllPinsForTests)
	cm := clockmgr.Init("test", make(chan event.Event), nil, nil, nil, nil)
	resolver := network.NewInterfaceResolverWithInterfaces([]string{"lonp0"})
	stale, _ := resolver.Resolve("lo")
	require.Equal(t, "lonp0", stale)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	oldPrefix := configPrefix
	configPrefix = t.TempDir()
	t.Cleanup(func() { configPrefix = oldPrefix })
	dn := &Daemon{ctx: ctx, processManager: &ProcessManager{clockMgr: cm}, readyTracker: &ReadyTracker{},
		ptpUpdate: &LinuxPTPConfUpdate{rendered: renderedConfig{profiles: []ptpv1.PtpProfile{{
			Name: utils.ToPtr("ptpconfig_test"), Interface: utils.ToPtr("lo"), Ptp4lOpts: utils.ToPtr(""), PtpSettings: map[string]string{"clockType": TGM},
		}}}}, hwconfigs: &[]ptpv1.HwConfig{}, refreshNodePtpDevice: new(bool),
		interfaceResolver: resolver, hardwareConfigManager: hardwareconfig.NewHardwareConfigManager(nil, "", nil)}
	hw := ptpv2alpha1.HardwareConfig{Spec: ptpv2alpha1.HardwareConfigSpec{RelatedPtpProfileName: "test", Profile: ptpv2alpha1.HardwareProfile{
		ClockType: utils.ToPtr(hardwareconfig.ClockTypeTGM), ClockChain: &ptpv2alpha1.ClockChain{},
	}}}
	require.True(t, dn.ptpUpdate.setHardwareConfigs([]ptpv2alpha1.HardwareConfig{hw}))
	require.NoError(t, dn.applyNodePTPProfiles(nil))
	t.Run("refreshes stale interface cache", func(t *testing.T) {
		if _, err := os.Stat("/sys/class/net/lo"); err != nil {
			t.Skipf("requires Linux sysfs with a loopback interface: %v", err)
		}
		iface, _ := resolver.Resolve("lo")
		require.Equal(t, "lo", iface, "the manager's resolver is unset, so only the daemon can refresh this cache")
	})
}

type observedProcessStateCondition struct {
	process.OnProcessState
	observed chan event.PTPState
}

func (c observedProcessStateCondition) MetByCurrentState(p process.Process, sourceUp process.SourceStateQuery, stats process.EventStats) bool {
	state := stats.States[c.ConfigName][event.EventSource(c.Source)]
	select {
	case c.observed <- state:
	default:
	}
	return c.OnProcessState.MetByCurrentState(p, sourceUp, stats)
}

func waitForObservedState(t *testing.T, states <-chan event.PTPState, expected event.PTPState) {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case state := <-states:
			if state == expected {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for evaluated state %s", expected)
		}
	}
}

func TestStatsUpdatesWaitForClockConsumer(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 1})
	waiter := ct.AddProcess(&stubProcess{
		name: "waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
		},
	})
	ct.StartPM() // Deliberately leave the clock consumer stopped.
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
	require.Eventually(t, func() bool { return len(ct.pm.eventsOut) == 1 }, time.Second, time.Millisecond,
		"raw data must go through the clock-manager channel")
	assert.Zero(t, waiter.Starts(), "forwarding a sample is not the same as evaluating it")

	ct.StartCM()
	require.Eventually(t, func() bool { return waiter.Starts() == 1 }, time.Second, time.Millisecond,
		"the pushed snapshot must start the waiter without another input event or a periodic tick")
}

func TestStatsUpdatesReconcileAlreadyReadyClock(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 1})
	ct.cm.ProcessEvent(event.Event{Source: event.PHC2SYS, CfgName: ptp4lConfig, IFace: clockRealTime, Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 10}})
	waiter := ct.AddProcess(&stubProcess{
		name: "late-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
		},
	})
	ct.StartPM()
	require.Eventually(t, func() bool { return waiter.Starts() == 1 }, time.Second, time.Millisecond,
		"the retained snapshot must recover already-satisfied prerequisites without a query")
}

func TestSourceQualificationStartupAndRestart(t *testing.T) {
	ct := NewCondiitonsTester(t, event.TBC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 1})
	generation, err := ct.cm.ConfigureSourceQualification(ptp4lConfig, []string{"tr0"}, utils.QualificationConfig{
		QualifiedThreshold: 100, DisqualifiedThreshold: 200, QualifiedSamples: 1, DisqualifiedSamples: 1}, nil)
	require.NoError(t, err)
	setQualified := func(qualified bool) {
		if qualified {
			ct.cm.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, IFace: "tr0", Data: &event.PTPSourceObservation{
				Generation: generation, PortRole: utils.ToPtr(parserconstants.PortRoleSlave)}})
		}
		ct.cm.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: ptp4lConfig, IFace: "tr0", Data: &event.PTPSourceObservation{
			Generation: generation, ServoState: "s2", Offset: 10, SourceLost: !qualified}})
	}
	setQualified(true)
	setQualified(false) // no historical TRUE may release the pending process
	waiter := ct.AddProcess(&stubProcess{
		name: event.Ts2PhcProcessName, cfgName: "ts2phc.0.config", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: &process.All{Conditions: []process.Condition{
				process.OnSourceQualified{ConfigName: ptp4lConfig},
				process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
			}},
		},
	})
	ct.cm.ProcessEvent(event.Event{Source: event.PHC2SYS, CfgName: ptp4lConfig, IFace: clockRealTime, Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 10}})
	ct.pm.reconcileForTest(context.Background())
	require.Zero(t, waiter.Starts())
	setQualified(true)
	ct.pm.reconcileForTest(context.Background())
	require.Equal(t, 1, waiter.Starts())
	setQualified(false)
	ct.pm.reconcileForTest(context.Background())
	require.Zero(t, waiter.Stops(), "qualification is not a downstream kill policy")
	// A dead process waits for its source before restarting.
	waiter.mu.Lock()
	waiter.state = process.Dead
	waiter.mu.Unlock()
	ct.pm.reconcileForTest(ct.ctx)
	require.Equal(t, 1, waiter.Starts(), "an exit in the same tick waits before restarting")
	ct.pm.withActiveGeneration(ct.ctx, func() {
		ct.pm.reconcileWaiting(ct.ctx, true)
	})
	ct.pm.startWG.Wait()
	require.Equal(t, 1, waiter.Starts())
	setQualified(true)
	ct.pm.withActiveGeneration(ct.ctx, func() {
		ct.pm.reconcileWaiting(ct.ctx, true)
	})
	ct.pm.startWG.Wait()
	require.Equal(t, 2, waiter.Starts())
}

func TestStatsUpdatesDoNotLatchDegradedReadiness(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 1})
	observedStates := make(chan event.PTPState, 10)
	waiter := ct.AddProcess(&stubProcess{
		name: "mixed-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: &process.All{Conditions: []process.Condition{
				observedProcessStateCondition{
					OnProcessState: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
					observed:       observedStates,
				},
				process.OnPluginEvent{EventName: "ready"},
			}},
		},
	})
	ct.Start()
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
	waitForObservedState(t, observedStates, event.PTP_LOCKED)
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_FREERUN, 200)
	waitForObservedState(t, observedStates, event.PTP_FREERUN)
	ct.SendPluginEvent("plugin", "ready")
	assert.Zero(t, waiter.Starts(), "a previously ready clock cannot satisfy the conjunction after degradation")
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
	waitForObservedState(t, observedStates, event.PTP_LOCKED)
	require.Eventually(t, func() bool { return waiter.Starts() == 1 }, time.Second, time.Millisecond)
}

func TestStatsUpdatesCanStopOnEvaluatedClockState(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 1})
	running := ct.AddProcess(&stubProcess{
		name: "running", state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStop: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_FREERUN},
		},
	})
	ct.Start()
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
	assert.Zero(t, running.Stops())
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_FREERUN, 200)
	require.Eventually(t, func() bool { return running.Stops() == 1 }, time.Second, time.Millisecond)
}

func TestStatsUpdatesDoNotReplayPluginActions(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	p := ct.AddProcess(&stubProcess{
		name: "plugin-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: "ready"},
			process.ActionStop:  process.OnPluginEvent{EventName: "ready"},
		},
	})
	ct.Start()
	ct.SendPluginEvent("plugin", "ready")
	require.Eventually(t, func() bool { return p.Starts() == 1 }, time.Second, time.Millisecond)
	ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
	assert.Zero(t, p.Stops(), "a pushed snapshot cannot replay the earlier plugin event as a stop action")
	ct.SendPluginEvent("plugin", "ready")
	require.Eventually(t, func() bool { return p.Stops() == 1 }, time.Second, time.Millisecond)
}

func TestStatsUpdatesUsePushedStatesAndWindowsWithoutClockManager(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates := make(chan process.EventStats, 1)
	waiter := &stubProcess{
		name: "snapshot-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: &process.All{Conditions: []process.Condition{
				process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
				process.OnStateAndOffsetForCount{ClockID: ptp4lConfig, ConfigName: ptp4lConfig, Source: event.PTP4l, State: event.PTP_LOCKED, MaxOffset: 100, Count: 1},
			}},
		},
	}
	pm := &ProcessManager{process: []process.Process{waiter}, eventsIn: make(chan event.Event), statsIn: updates}
	pm.startEvents(ctx)
	w := utils.NewWindow(3)
	w.Insert(10)
	w.Insert(20)
	updates <- process.EventStats{
		States:  map[string]map[event.EventSource]event.PTPState{ptp4lConfig: {event.PTP4l: event.PTP_LOCKED, event.PHC2SYS: event.PTP_LOCKED}},
		Windows: map[string]map[event.EventSource]utils.ROWindow{ptp4lConfig: {event.PTP4l: w.Snapshot()}},
	}
	require.Eventually(t, func() bool { return waiter.Starts() == 1 }, time.Second, time.Millisecond,
		"the process manager must use the delivered snapshot, without a ClockManager or a stats query")
}

// TestWaitingStartUsesLatestReadiness prevents a stale snapshot from starting a process.
func TestWaitingStartUsesLatestReadiness(t *testing.T) {
	updates := make(chan process.EventStats, 1)
	waiter := &stubProcess{name: "waiter", conds: map[process.Action]process.Condition{
		process.ActionStart: process.OnSourceQualified{ConfigName: ptp4lConfig},
	}}
	pm := &ProcessManager{process: []process.Process{waiter}, statsIn: updates,
		latestStats: process.EventStats{SourceQualified: map[string]bool{ptp4lConfig: true}}}
	updates <- process.EventStats{SourceQualified: map[string]bool{ptp4lConfig: false}}
	pm.reconcileForTest(context.Background())
	require.Zero(t, waiter.Starts())
	updates <- process.EventStats{SourceQualified: map[string]bool{ptp4lConfig: true}}
	pm.reconcileForTest(context.Background())
	require.Equal(t, 1, waiter.Starts())
}

func TestStatsUpdatesUseNewestQueuedStateForPluginReconciliation(t *testing.T) {
	ready := process.EventStats{States: map[string]map[event.EventSource]event.PTPState{ptp4lConfig: {event.PHC2SYS: event.PTP_LOCKED}}}
	degraded := process.EventStats{States: map[string]map[event.EventSource]event.PTPState{ptp4lConfig: {event.PHC2SYS: event.PTP_FREERUN}}}
	updates := make(chan process.EventStats, 1)
	waiter := &stubProcess{
		name: "mixed-snapshot-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: &process.All{Conditions: []process.Condition{
				process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
				process.OnPluginEvent{EventName: "ready"},
			}},
		},
	}
	pm := &ProcessManager{process: []process.Process{waiter}, statsIn: updates, latestStats: ready}
	updates <- degraded
	pm.withActiveGeneration(t.Context(), func() {
		pm.evalActions(t.Context(), event.PluginEvent("plugin", "ready"))
	})
	pm.reconcileForTest(context.Background())
	assert.Zero(t, waiter.Starts(), "a newer pushed degradation must override the previously cached LOCKED state")
	updates <- ready
	pm.reconcileForTest(context.Background())
	assert.Equal(t, 1, waiter.Starts())
}

func TestStatsUpdatesClearCachedReadiness(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "cleared snapshot", true: "closed input"}[closed], func(t *testing.T) {
			updates := make(chan process.EventStats, 1)
			waiter := &stubProcess{
				name: "invalidated-waiter", state: process.Created,
				conds: map[process.Action]process.Condition{
					process.ActionStart: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
				},
			}
			pm := &ProcessManager{
				process: []process.Process{waiter}, statsIn: updates,
				latestStats: process.EventStats{States: map[string]map[event.EventSource]event.PTPState{ptp4lConfig: {event.PHC2SYS: event.PTP_LOCKED}}},
			}
			if closed {
				close(updates)
			} else {
				updates <- process.EventStats{}
			}
			pm.reconcileForTest(context.Background())
			assert.Zero(t, waiter.Starts(), "invalidated clock data must not survive in the cached snapshot")
			assert.Empty(t, pm.latestStats.States)
			if closed {
				assert.Nil(t, pm.statsIn)
			}
		})
	}
}
