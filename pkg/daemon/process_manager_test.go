package daemon

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/addons/generic"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clockmgr"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ipc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	ptpv1 "github.com/k8snetworkplumbingwg/ptp-operator/api/v1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

const (
	testETH0         = "eth0"
	testE810         = "e810"
	testPtp4l1Config = "ptp4l.1.config"
	clockTypeSetting = "clockType"
	testTs2phcConfig = "ts2phc.0.config"
	ntpfailover      = "ntpfailover"
)

type stubProcess struct {
	name       string
	cfgName    string
	clockType  event.ClockType
	iface      string
	state      process.State
	generation uint64
	starts     int
	stops      int
	deps       []process.Process
	conds      map[process.Action]process.Condition
	profile    *ptpv1.PtpProfile
	mu         sync.RWMutex
}

func (s *stubProcess) Name() string {
	return s.name
}

func (s *stubProcess) ConfigName() string { return s.cfgName }
func (s *stubProcess) SyncInitialState()  {}
func (s *stubProcess) Start(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starts++
	s.state = process.Running
	return nil
}
func (s *stubProcess) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stops++
	s.state = process.Stopped
	return nil
}
func (s *stubProcess) Starts() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.starts
}
func (s *stubProcess) Stops() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stops
}
func (s *stubProcess) Conditions() map[process.Action]process.Condition {
	return s.conds
}
func (s *stubProcess) State() process.State {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

// SetState updates the state under the mutex used by State.
func (s *stubProcess) SetState(state process.State) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = state
}
func (s *stubProcess) Profile() *ptpv1.PtpProfile { return s.profile }
func (s *stubProcess) ClockType() event.ClockType {
	if s.clockType == "" {
		return event.OC
	}
	return s.clockType
}
func (s *stubProcess) DependentProcesses() []process.Process {
	return s.deps
}
func (s *stubProcess) Generation() uint64 { return s.generation }
func (s *stubProcess) IFace() string      { return s.iface }

func newStubProcess(p process.Process) *stubProcess {
	if p == nil {
		return nil
	}
	var deps []process.Process
	for _, d := range p.DependentProcesses() {
		deps = append(deps, newStubProcess(d))
	}
	return &stubProcess{
		name:    p.Name(),
		cfgName: p.ConfigName(),
		state:   p.State(),
		conds:   p.Conditions(),
		profile: p.Profile(),
		deps:    deps,
	}
}

func stringPtr(s string) *string { return utils.ToPtr(s) }

type ConditionsTester struct {
	dn     *Daemon
	pm     *ProcessManager
	cm     *clockmgr.ClockManager
	clks   map[string]*clock.Clock
	ctx    context.Context
	cancel context.CancelFunc
	t      *testing.T
}

func NewCondiitonsTester(t *testing.T, clockType event.ClockType, cfgNames ...string) *ConditionsTester {
	t.Helper()

	origPrefix := configPrefix
	configPrefix = t.TempDir()
	t.Cleanup(func() { configPrefix = origPrefix })

	inbound := make(chan event.Event, 20)
	handler := make(chan event.Event, 20)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	c := &ConditionsTester{
		t:      t,
		ctx:    ctx,
		cancel: cancel,
		pm: &ProcessManager{
			eventsIn:  inbound,
			eventsOut: handler,
		},
		clks: make(map[string]*clock.Clock),
	}

	cm := clockmgr.Init("test-node", handler, nil, nil, nil, nil)
	pm := c.pm
	pm.clockMgr = cm
	pm.statsIn = cm.StatsUpdatesCh()
	dn := &Daemon{
		processManager: pm,
	}
	pm.daemon = dn
	c.dn = dn
	c.cm = cm

	for _, n := range cfgNames {
		var (
			clk clock.Clock
			err error
		)

		switch clockType {
		case event.GM:
			clk, err = clock.NewGM(n, cm.GetUtcOffset, &pmc.MockClient{})
			assert.NoError(t, err)
		case event.TBC:
			clk, err = clock.NewTBC(n, cm.GetUtcOffset, &pmc.MockClient{}, "ptp4.1.config")
			assert.NoError(t, err)
		case event.BC:
			clk, err = clock.NewBC(n, false, event.PtpClockThreshold{})
			assert.NoError(t, err)
		default:
			clk, err = clock.NewBC(n, true, event.PtpClockThreshold{})
			assert.NoError(t, err)
		}
		err = cm.AddClock(clk)
		assert.NoError(t, err)

		c.clks[n] = &clk
	}

	return c
}

func (c *ConditionsTester) Daemon() *Daemon {
	return c.dn
}

func (c *ConditionsTester) Env(runID int, profile *ptpv1.PtpProfile, clockType event.ClockType, oSClockConfigs *ProfileTopology) ptpProcessEnv {
	return ptpProcessEnv{
		runID:       runID,
		nodeProfile: profile,
		clockType:   clockType,
		dn:          c.dn,
		hasFailover: profile.Plugins != nil && profile.Plugins[ntpfailover] != nil,
		topology:    oSClockConfigs,
	}
}

func (c *ConditionsTester) AddProcess(p process.Process) *stubProcess {
	s, ok := p.(*stubProcess)
	if !ok {
		s = newStubProcess(p)
	}
	c.pm.process = append(c.pm.process, s)
	return s
}

func (c *ConditionsTester) StartPM() {
	c.pm.processOnce.Do(func() {
		go c.pm.processEvents(c.ctx)
	})
}

func (c *ConditionsTester) StartCM() {
	go c.cm.ProcessEvents(c.ctx)
}

func (c *ConditionsTester) Start() {
	c.StartPM()
	c.StartCM()
}

func (c *ConditionsTester) StartProcesses() {
	c.pm.StartProcesses(c.ctx)
}

func (c *ConditionsTester) sendEvent(ev event.Event) {
	c.pm.eventsIn <- ev
	time.Sleep(5 * time.Millisecond)
}

func (c *ConditionsTester) SendProcessStatus(source event.EventSource, cfgName string, status int64) {
	c.SendProcessStatusWithGeneration(source, cfgName, status, 0)
}

// SendProcessStatusWithGeneration sends a process status event attributed to
// the process instance stamped with the given generation.
func (c *ConditionsTester) SendProcessStatusWithGeneration(source event.EventSource, cfgName string, status int64, generation uint64) {
	c.sendEvent(event.ProcessStatusEventWithGeneration(source, cfgName, event.OC, "", status, generation))
}

// SyncEventLoop blocks until the processEvents loop has fully handled every
// event sent before this call: it sends a marker event and waits for it on
// eventsOut. Events forwarded by the earlier sends are drained and returned.
// Only usable while StartCM is not running (it consumes eventsOut).
func (c *ConditionsTester) SyncEventLoop(t *testing.T) []event.Event {
	t.Helper()
	const barrier = event.EventSource("eventloop-barrier")
	c.pm.eventsIn <- event.PluginEvent(barrier, "probe")
	forwarded := []event.Event{}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case got := <-c.pm.eventsOut:
			if got.Source == barrier {
				return forwarded
			}
			forwarded = append(forwarded, got)
		case <-deadline:
			t.Fatal("timed out waiting for event-loop barrier")
			return forwarded
		}
	}
}

func (c *ConditionsTester) SendPluginEvent(plugin, eventName string) {
	c.sendEvent(event.PluginEvent(event.EventSource(plugin), eventName))
}

func (c *ConditionsTester) SendOffsetClock(source event.EventSource, _, cfgName string, state event.PTPState, offset int64) {
	ev := event.Event{
		Source:  source,
		CfgName: cfgName,
		IFace:   testETH0,
		Data: &event.OffsetData{
			State:  state,
			Offset: offset,
		},
	}
	c.sendEvent(ev)
}

func (c *ConditionsTester) SendOffset(source event.EventSource, cfgName string, state event.PTPState, offset int64) {
	c.SendOffsetClock(source, cfgName, cfgName, state, offset)
}

func (c *ConditionsTester) SendOffsetSamples(source event.EventSource, cfgName string, state event.PTPState, offset int64, count int) {
	for i := 0; i < count; i++ {
		c.SendOffset(source, cfgName, state, offset)
	}
}

func (c *ConditionsTester) SendOffsetClockSamples(source event.EventSource, clockID, cfgName string, state event.PTPState, offset int64, count int) {
	for i := 0; i < count; i++ {
		c.SendOffsetClock(source, clockID, cfgName, state, offset)
	}
}

func applyProfilesWithStubProcesses(t *testing.T, ct *ConditionsTester, files ...string) ([]*stubProcess, []ptpv1.PtpProfile) {
	t.Helper()
	RegisterMetrics("test-node")

	profiles := make([]ptpv1.PtpProfile, len(files))
	for i, file := range files {
		profile, err := loadProfile("testdata/" + file)
		require.NoError(t, err)
		profile.PtpSettings["unitTest"] = t.TempDir()
		profiles[i] = *profile
	}

	dn := NewDaemonForTests(&ReadyTracker{}, ct.pm)
	dn.processManager.clockMgr = ct.cm
	dn.processManager.daemon = dn
	ct.dn = dn
	t.Cleanup(dn.cancel)

	topology, err := NewProfileTopology(profiles)
	require.NoError(t, err)
	controlledRunIDs := reconcileRelatedProfiles(profiles)
	for runID := range profiles {
		profile := &profiles[runID]
		if controlledID, ok := controlledRunIDs[*profile.Name]; ok {
			profile.PtpSettings["controlledId"] = strconv.Itoa(controlledID)
		}
		require.NoError(t, dn.applyNodePtpProfile(runID, profile, &topology))
	}

	realProcesses := ct.pm.process
	ct.pm.process = nil
	var processes []*stubProcess
	for _, p := range realProcesses {
		root := ct.AddProcess(p)
		collectStubProcesses(root, &processes, make(map[*stubProcess]bool))
	}
	return processes, profiles
}

func collectStubProcesses(p *stubProcess, out *[]*stubProcess, seen map[*stubProcess]bool) {
	if p == nil || seen[p] {
		return
	}
	seen[p] = true
	*out = append(*out, p)
	for _, dep := range p.deps {
		if stub, ok := dep.(*stubProcess); ok {
			collectStubProcesses(stub, out, seen)
		}
	}
}

func assertRejectedStartupOffsets(t *testing.T, ct *ConditionsTester, p *stubProcess, source event.EventSource, cfgName string) {
	t.Helper()
	ct.SendOffset(event.GPSD, cfgName, event.PTP_LOCKED, 0)
	ct.SendOffset(source, cfgName, event.PTP_FREERUN, 0)
	ct.SendOffset(source, cfgName, event.PTP_LOCKED, int64(1<<63-1))
	assert.Zero(t, p.Starts(), "%s started on wrong-source, unlocked, or out-of-range samples", p.Name())
}

func findStubProcess(processes []*stubProcess, name string) *stubProcess {
	for _, p := range processes {
		if p.Name() == name {
			return p
		}
	}
	return nil
}

func findStubProcessForProfile(processes []*stubProcess, name, profileName string) *stubProcess {
	for _, p := range processes {
		if p.Name() == name && p.Profile() != nil && p.Profile().Name != nil && *p.Profile().Name == profileName {
			return p
		}
	}
	return nil
}

func assertConstructedProcessesRunning(t *testing.T, processes []*stubProcess) {
	t.Helper()
	require.NotEmpty(t, processes, "profile must construct processes")
	assert.Eventually(t, func() bool {
		for _, p := range processes {
			if p.State() != process.Running {
				return false
			}
		}
		return true
	}, 2*time.Second, 10*time.Millisecond, "constructed process graph did not start")
	for _, p := range processes {
		assert.Equal(t, 1, p.Starts(), "%s should start exactly once", p.Name())
	}
}

func TestApplyNodePtpProfileStartupConditions(t *testing.T) {
	t.Run("T-GM", func(t *testing.T) {
		ct := NewCondiitonsTester(t, event.GM)
		processes, _ := applyProfilesWithStubProcesses(t, ct, "profile-tgm.yaml")
		ts2phc := findStubProcess(processes, event.Ts2PhcProcessName)
		phc2sys := findStubProcess(processes, event.Phc2SysProcessName)
		require.NotNil(t, ts2phc)
		require.NotNil(t, phc2sys)

		ct.StartProcesses()
		ct.StartCM()
		assert.Zero(t, ts2phc.Starts(), "T-GM ts2phc must wait for its constructed process-up condition")
		gpsd := findStubProcess(processes, event.GpsdProcessName)
		gpspipe := findStubProcess(processes, event.GpsPipeProcessName)
		require.NotNil(t, gpsd)
		require.NotNil(t, gpspipe)
		ct.SendProcessStatus(event.GPSD, gpsd.ConfigName(), PtpProcessUp)
		ct.SendProcessStatus(event.GPSPIPE, gpspipe.ConfigName(), PtpProcessUp)
		assert.Eventually(t, func() bool { return ts2phc.State() == process.Running }, 2*time.Second, 10*time.Millisecond)

		assertRejectedStartupOffsets(t, ct, phc2sys, event.TS2PHC, ts2phc.ConfigName())
		ct.SendOffsetSamples(event.TS2PHC, ts2phc.ConfigName(), event.PTP_LOCKED, 0, 5)
		assertConstructedProcessesRunning(t, processes)
	})

	t.Run("T-BC", func(t *testing.T) {
		ct := NewCondiitonsTester(t, event.TBC)
		processes, profiles := applyProfilesWithStubProcesses(t, ct, "profile-tbc-tt.yaml", "profile-tbc-tr.yaml")
		ttProfileName := *profiles[0].Name
		trProfileName := *profiles[1].Name
		phc2sys := findStubProcessForProfile(processes, event.Phc2SysProcessName, trProfileName)
		ts2phc := findStubProcessForProfile(processes, event.Ts2PhcProcessName, trProfileName)
		ptp4l := findStubProcessForProfile(processes, event.Ptp4lProcessName, trProfileName)
		require.NotNil(t, phc2sys)
		require.NotNil(t, ts2phc)
		require.NotNil(t, ptp4l)
		require.NotNil(t, findStubProcessForProfile(processes, event.Ptp4lProcessName, ttProfileName))

		ct.StartProcesses()
		ct.StartCM()
		assert.Zero(t, phc2sys.Starts())
		assert.Zero(t, ts2phc.Starts())
		for _, ptp4lProcess := range processes {
			if ptp4lProcess.Name() == event.Ptp4lProcessName {
				ct.SendProcessStatus(event.PTP4l, ptp4lProcess.ConfigName(), PtpProcessUp)
			}
		}

		assertRejectedStartupOffsets(t, ct, phc2sys, event.PTP4l, ptp4l.ConfigName())
		ct.SendOffsetSamples(event.PTP4l, ptp4l.ConfigName(), event.PTP_LOCKED, 0, 5)
		assert.Eventually(t, func() bool { return phc2sys.State() == process.Running }, 2*time.Second, 10*time.Millisecond)

		assertRejectedStartupOffsets(t, ct, ts2phc, event.PHC2SYS, ptp4l.ConfigName())
		ct.SendOffsetSamples(event.PTP4l, ptp4l.ConfigName(), event.PTP_LOCKED, 0, 5)
		ct.SendOffsetSamples(event.PHC2SYS, ptp4l.ConfigName(), event.PTP_LOCKED, 0, 5)
		assert.Zero(t, ts2phc.Starts(), "raw LOCKED must not bypass the OS-clock debounce")
		ct.SendOffsetSamples(event.PHC2SYS, ptp4l.ConfigName(), event.PTP_LOCKED, 0, defaultSysOffsetSamples-5)
		assertConstructedProcessesRunning(t, processes)
	})
}

func TestForwardEvents_HopsEvent(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.pm.clockMgr = nil // Without a clock manager, retain channel forwarding.
	ct.StartPM()

	want := event.Event{
		Source:    event.PTP4l,
		CfgName:   ptp4lConfig,
		ClockType: event.OC,
		Reset:     true,
	}
	ct.sendEvent(want)

	select {
	case got := <-ct.pm.eventsOut:
		assert.Equal(t, want, got)
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive hopped event on handlerChannel")
	}
}

func TestProcessManager_ConditionsWaitForEvaluatedOSClockState(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	ct.cm.ConfigureOSClockFilter(clock.OSClockFilterConfig{InSyncThreshold: 50, OutOfSyncThreshold: 100, Samples: 3})
	stateWaiter := ct.AddProcess(&stubProcess{
		name: "state-waiter", state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessState{ConfigName: ptp4lConfig, Source: string(event.PHC2SYS), State: event.PTP_LOCKED},
		},
	})
	ct.Start()
	for i := 1; i <= 3; i++ {
		ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, 10)
		if i < 3 {
			assert.Zero(t, stateWaiter.Starts(), "raw state must not satisfy state conditions")
		}
	}
	require.Eventually(t, func() bool { return stateWaiter.Starts() == 1 }, time.Second, time.Millisecond,
		"the settling sample itself must satisfy conditions, without waiting for another event")
}

func TestForwardEvents_CancelReturns(t *testing.T) {
	inbound := make(chan event.Event)
	handler := make(chan event.Event)
	pm := &ProcessManager{
		eventsIn:  inbound,
		eventsOut: handler,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pm.processEvents(ctx)
		close(done)
	}()

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("forwardEvents did not return after cancel")
	}
}

func TestForwardEvents_ProcessStatusDownDeadRestarts(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	stub := ct.AddProcess(&stubProcess{name: string(event.PTP4l), cfgName: ptp4lConfig, state: process.Dead})
	ct.StartPM()

	ct.SendProcessStatus(event.PTP4l, ptp4lConfig, PtpProcessDown)

	assert.Eventually(t, func() bool { return stub.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Len(t, ct.pm.eventsOut, 1, "process-down event must be forwarded")
}

func TestForwardEvents_Phc2sysDownEmitsOSClockFreerun(t *testing.T) {
	ct := NewCondiitonsTester(t, event.BC)
	cache := ipc.NewCache(20)
	ct.cm = clockmgr.Init("test-node", ct.pm.eventsOut, nil, nil, nil, cache)
	ct.pm.clockMgr = ct.cm
	ct.pm.statsIn = ct.cm.StatsUpdatesCh()
	const cfg = "phc2sys.0.config"
	stub := ct.AddProcess(&stubProcess{name: event.Phc2SysProcessName, cfgName: cfg, state: process.Dead})
	ct.Start()
	ct.pm.eventsIn <- event.Event{Source: event.PHC2SYS, CfgName: cfg, IFace: "CLOCK_REALTIME", Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 10}}
	select {
	case msg := <-cache.Out():
		require.Equal(t, ipc.TypeOSClockState, msg.Type)
		require.Equal(t, ipc.StateLocked, msg.Values.(ipc.StateValue).State)
	case <-time.After(time.Second):
		t.Fatal("OS clock did not become LOCKED")
	}

	ct.SendProcessStatus(event.PHC2SYS, cfg, PtpProcessDown)

	select {
	case msg := <-cache.Out():
		require.Equal(t, ipc.TypeOSClockState, msg.Type)
		require.Equal(t, ipc.StateFreerun, msg.Values.(ipc.StateValue).State)
	case <-time.After(time.Second):
		t.Fatal("phc2sys down did not emit OS clock FREERUN")
	}
	assert.Eventually(t, func() bool { return stub.Starts() == 1 }, time.Second, time.Millisecond)
}

func TestProcessStatusEventsUpdateMetrics(t *testing.T) {
	const configName = "phc2sys.999.config"
	ct := NewCondiitonsTester(t, event.BC)
	// oldGen identifies a superseded instance that shared this name and config.
	oldGen := nextProcessGeneration()
	stub := ct.AddProcess(&stubProcess{
		name:       event.Phc2SysProcessName,
		cfgName:    configName,
		state:      process.Running,
		generation: nextProcessGeneration(),
	})
	ct.StartPM()

	status := ProcessStatus.WithLabelValues(event.Phc2SysProcessName, NodeName, configName)
	restarts := ProcessRestartCount.WithLabelValues(event.Phc2SysProcessName, NodeName, configName)
	t.Cleanup(func() {
		ProcessStatus.DeleteLabelValues(event.Phc2SysProcessName, NodeName, configName)
		ProcessRestartCount.DeleteLabelValues(event.Phc2SysProcessName, NodeName, configName)
	})

	// UP from the running instance sets the gauge and bumps the restart counter.
	ct.SendProcessStatusWithGeneration(event.PHC2SYS, configName, PtpProcessUp, stub.generation)
	ct.SyncEventLoop(t)
	assert.Equal(t, float64(1), testutil.ToFloat64(status))
	assert.Equal(t, float64(1), testutil.ToFloat64(restarts))

	// Stale DOWN: a superseded instance's event (mismatched generation)
	// arrives while this instance is Running. Emitters always send DOWN only
	// after moving to Dead/Stopped, so this can only be a stale event: the
	// gauge must stay 1, no restart may happen, and the event must not
	// reach the clock manager.
	ct.SendProcessStatusWithGeneration(event.PHC2SYS, configName, PtpProcessDown, oldGen)
	forwarded := ct.SyncEventLoop(t)
	assert.Empty(t, forwarded, "stale DOWN must not be forwarded")
	assert.Equal(t, float64(1), testutil.ToFloat64(status), "stale DOWN must not update the gauge")
	assert.Equal(t, float64(1), testutil.ToFloat64(restarts))
	assert.Zero(t, stub.Starts(), "stale DOWN must not restart the process")

	// Legitimate death: the instance is Dead and its DOWN event carries the
	// current generation, so the gauge drops to 0, the event is forwarded,
	// and the process is restarted.
	stub.SetState(process.Dead)
	ct.SendProcessStatusWithGeneration(event.PHC2SYS, configName, PtpProcessDown, stub.generation)
	forwarded = ct.SyncEventLoop(t)
	assert.Len(t, forwarded, 1, "legitimate DOWN must be forwarded to the clock manager")
	require.Eventually(t, func() bool { return testutil.ToFloat64(status) == 0 }, time.Second, time.Millisecond)
	assert.Equal(t, float64(1), testutil.ToFloat64(restarts))
	assert.Equal(t, 1, stub.Starts(), "legitimate DOWN must restart the dead process")
}

// TestProcessStatusStaleEventFromSupersededInstanceRejected mirrors a profile
// reapplication: the process list is replaced with instances reusing the same
// name and config, and a superseded instance's DOWN event arrives after the
// replacement's UP event.
func TestProcessStatusStaleEventFromSupersededInstanceRejected(t *testing.T) {
	const configName = "ptp4l.0.config"
	origNodeName := NodeName
	NodeName = "test-node"
	t.Cleanup(func() { NodeName = origNodeName })
	t.Cleanup(func() {
		ProcessStatus.DeleteLabelValues(event.Ptp4lProcessName, NodeName, configName)
		ProcessRestartCount.DeleteLabelValues(event.Ptp4lProcessName, NodeName, configName)
	})

	gauge := func() float64 {
		return testutil.ToFloat64(ProcessStatus.WithLabelValues(event.Ptp4lProcessName, NodeName, configName))
	}
	restarts := func() float64 {
		return testutil.ToFloat64(ProcessRestartCount.WithLabelValues(event.Ptp4lProcessName, NodeName, configName))
	}

	ct := NewCondiitonsTester(t, event.OC)
	old := ct.AddProcess(&stubProcess{
		name:       event.Ptp4lProcessName,
		cfgName:    configName,
		state:      process.Running,
		generation: nextProcessGeneration(),
	})
	ct.StartPM()

	// The old instance is up.
	ct.SendProcessStatusWithGeneration(event.PTP4l, configName, PtpProcessUp, old.generation)
	ct.SyncEventLoop(t)
	require.Equal(t, float64(1), gauge())
	require.Equal(t, float64(1), restarts())

	// Profile reapply, modeled with a fresh manager whose registry contains
	// only the replacement — the view the event loop has after
	// applyNodePTPProfiles replaces the process list. Mutating the live
	// registry instead would race with the running event loop.
	ct = NewCondiitonsTester(t, event.OC)
	replacement := ct.AddProcess(&stubProcess{
		name:       event.Ptp4lProcessName,
		cfgName:    configName,
		state:      process.Running,
		generation: nextProcessGeneration(),
	})
	ct.StartPM()
	ct.SendProcessStatusWithGeneration(event.PTP4l, configName, PtpProcessUp, replacement.generation)
	ct.SyncEventLoop(t)
	require.Equal(t, float64(2), restarts())
	assert.Equal(t, float64(1), gauge())

	// The old instance's delayed DOWN, emitted from its run() goroutine after
	// the replacement's UP, must be dropped entirely: the gauge stays 1, the
	// replacement is not restarted, and the event is not forwarded.
	ct.SendProcessStatusWithGeneration(event.PTP4l, configName, PtpProcessDown, old.generation)
	forwarded := ct.SyncEventLoop(t)
	assert.Empty(t, forwarded, "stale DOWN must not be forwarded")
	assert.Equal(t, float64(1), gauge(), "stale DOWN must not zero the gauge of the running replacement")
	assert.Zero(t, replacement.Starts(), "stale DOWN must not restart the replacement")

	// A stale UP must not inflate the restart counter either.
	ct.SendProcessStatusWithGeneration(event.PTP4l, configName, PtpProcessUp, old.generation)
	ct.SyncEventLoop(t)
	assert.Equal(t, float64(2), restarts(), "stale UP must not increment process_restart_count")
	assert.Equal(t, float64(1), gauge())
}

// TestProcessStatusDownDoesNotRestartRetiredInstance parks the event loop on
// the blocking eventsOut forward of an accepted DOWN, retires the validated
// process with a reapply-style registry swap, and releases the send: the
// retired instance must not be restarted.
func TestProcessStatusDownDoesNotRestartRetiredInstance(t *testing.T) {
	const configName = "ptp4l.0.config"
	origNodeName := NodeName
	NodeName = "test-node"
	t.Cleanup(func() { NodeName = origNodeName })
	t.Cleanup(func() {
		ProcessStatus.DeleteLabelValues(event.Ptp4lProcessName, NodeName, configName)
		ProcessRestartCount.DeleteLabelValues(event.Ptp4lProcessName, NodeName, configName)
	})
	gauge := func() float64 {
		return testutil.ToFloat64(ProcessStatus.WithLabelValues(event.Ptp4lProcessName, NodeName, configName))
	}

	ct := NewCondiitonsTester(t, event.OC)
	// A crashed and its DOWN carries the current generation.
	a := ct.AddProcess(&stubProcess{
		name:       event.Ptp4lProcessName,
		cfgName:    configName,
		state:      process.Dead,
		generation: nextProcessGeneration(),
	})
	ct.StartPM()

	// Seed the gauge to 1 so that observing 0 proves the DOWN was processed:
	// a missing series also reads 0 through WithLabelValues.
	ProcessStatus.WithLabelValues(event.Ptp4lProcessName, NodeName, configName).Set(1)

	// Fill eventsOut so the DOWN's forward parks the event loop.
	for i := 0; i < cap(ct.pm.eventsOut); i++ {
		ct.pm.eventsOut <- event.PluginEvent("prefill", "probe")
	}
	ct.SendProcessStatusWithGeneration(event.PTP4l, configName, PtpProcessDown, a.generation)
	// The metric write happens after the lookup and before the blocking
	// forward: the 1 -> 0 transition proves the lookup finished, and the
	// full channel parks the loop before the post-forward recheck.
	require.Eventually(t, func() bool { return gauge() == 0 }, time.Second, time.Millisecond)

	// Reapply while parked: A is retired and a replacement is registered.
	ct.pm.process = nil
	ct.AddProcess(&stubProcess{
		name:       event.Ptp4lProcessName,
		cfgName:    configName,
		state:      process.Running,
		generation: nextProcessGeneration(),
	})

	// Release the send: the retired A must not be restarted.
	forwarded := ct.SyncEventLoop(t)
	assert.Equal(t, float64(0), gauge())
	assert.Zero(t, a.Starts(), "a DOWN validated before retirement must not restart the retired instance")
	assert.Len(t, forwarded, cap(ct.pm.eventsOut)+1, "the accepted DOWN is forwarded after the prefill markers")
}

// TestProcessStatusStampedEventWithoutOwnerIsDropped covers the reapplication
// gap: the old process list is cleared before replacements are registered,
// so a stamped event can arrive with no matching process. It must be dropped.
// Unattributed (generation 0) events keep the compatibility path.
func TestProcessStatusStampedEventWithoutOwnerIsDropped(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	ct.StartPM()

	ct.SendProcessStatusWithGeneration(event.PHC2SYS, "phc2sys.0.config", PtpProcessDown, nextProcessGeneration())
	forwarded := ct.SyncEventLoop(t)
	assert.Empty(t, forwarded, "ownerless stamped DOWN must not be forwarded")
	assert.Empty(t, ct.pm.eventsOut)

	ct.SendProcessStatus(event.PHC2SYS, "phc2sys.0.config", PtpProcessDown)
	forwarded = ct.SyncEventLoop(t)
	assert.Len(t, forwarded, 1, "unattributed DOWN keeps the compatibility path and is forwarded")
}

// TestProcessStatusStaleUpDoesNotSatisfyStartCondition ensures a stale UP
// cannot satisfy a dependent process's start condition. The source process
// is deliberately not Running in the registry so that only the event path
// (not current-state reconciliation) can satisfy the condition.
func TestProcessStatusStaleUpDoesNotSatisfyStartCondition(t *testing.T) {
	const configName = "ptp4l.0.config"
	ct := NewCondiitonsTester(t, event.OC)
	ptp4l := ct.AddProcess(&stubProcess{
		name:       event.Ptp4lProcessName,
		cfgName:    configName,
		state:      process.Created,
		generation: nextProcessGeneration(),
	})
	waiter := ct.AddProcess(&stubProcess{
		name:  "pmc",
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: configName},
		},
	})
	ct.StartPM()

	ct.SendProcessStatusWithGeneration(event.PTP4l, configName, PtpProcessUp, nextProcessGeneration())
	ct.SyncEventLoop(t)
	assert.Zero(t, waiter.Starts(), "stale UP must not satisfy the start condition")

	ct.SendProcessStatusWithGeneration(event.PTP4l, configName, PtpProcessUp, ptp4l.generation)
	ct.SyncEventLoop(t)
	assert.Equal(t, 1, waiter.Starts(), "current-generation UP must satisfy the start condition")
}

func TestForwardEvents_ProcessStatusDownStoppedNoRestart(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig)
	stub := ct.AddProcess(&stubProcess{name: string(event.PTP4l), state: process.Stopped})
	ct.StartPM()

	ct.SendProcessStatus(event.PTP4l, ptp4lConfig, PtpProcessDown)

	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, stub.starts)
	require.Len(t, ct.pm.eventsOut, 1, "process-down event must be forwarded")
}

func TestForwardEvents_ProcessStatusDownRestartsDep(t *testing.T) {
	ct := NewCondiitonsTester(t, event.GM, testTs2phcConfig)
	dep := &stubProcess{name: string(event.GPSD), cfgName: testTs2phcConfig, state: process.Dead}
	parent := ct.AddProcess(&stubProcess{name: string(event.TS2PHC), cfgName: testTs2phcConfig, state: process.Running, deps: []process.Process{dep}})
	ct.StartPM()

	ct.SendProcessStatus(event.GPSD, testTs2phcConfig, PtpProcessDown)

	assert.Eventually(t, func() bool { return dep.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, 0, parent.starts)
	require.Len(t, ct.pm.eventsOut, 1, "process-down event must be forwarded")
}

func TestStartProcesses_MissingConditionStartsImmediately(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	dep := &stubProcess{name: "gpspipe"}
	parent := ct.AddProcess(&stubProcess{name: "ts2phc", deps: []process.Process{dep}})

	ct.StartProcesses()

	assert.Equal(t, 1, dep.starts)
	assert.Equal(t, 1, parent.starts)
}

func TestStartProcesses_AlreadyRunningNotRestarted(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	parent := ct.AddProcess(&stubProcess{
		name:  "ts2phc",
		state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.GPSD, ConfigName: "ts2phc.0.config"},
		},
	})
	ct.SendProcessStatus(event.GPSD, "ts2phc.0.config", PtpProcessUp)
	time.Sleep(10 * time.Millisecond)
	assert.Equal(t, 0, parent.starts)
}

func TestForwardEvents_OnProcessUpStartsCreated(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: ptp4lConfig},
		},
	}
	parent := ct.AddProcess(&stubProcess{name: string(event.PTP4l), state: process.Running, deps: []process.Process{pmc}})
	ct.StartPM()

	ct.SendProcessStatus(event.PTP4l, ptp4lConfig, PtpProcessUp)

	assert.Eventually(t, func() bool { return pmc.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, 0, parent.starts)
}

func TestForwardEvents_OnProcessUpWrongSourceNoStart(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: ptp4lConfig},
		},
	}
	ct.AddProcess(&stubProcess{name: string(event.PTP4l), state: process.Running, deps: []process.Process{pmc}})
	ct.StartPM()

	ct.SendProcessStatus(event.GPSD, ptp4lConfig, PtpProcessUp)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, pmc.starts)

	ct.SendProcessStatus(event.PTP4l, ptp4lConfig, PtpProcessDown)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, pmc.starts)
}

func TestStartProcesses_ImmediateDoesNotCauseProcessToBeRestartedWhileRunning(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	parent := ct.AddProcess(&stubProcess{name: string(event.PTP4l)})
	ct.StartProcesses()
	assert.Equal(t, 1, parent.starts)

	ct.StartPM()
	ct.SendProcessStatus(event.PTP4l, ptp4lConfig, PtpProcessUp)
	assert.Eventually(t, func() bool { return parent.starts == 1 }, 5*time.Second, 1*time.Millisecond)
	assert.Empty(t, ct.pm.eventsOut, "ProcessStatusData must not be forwarded to handler")
}

func TestEvalActions_StopRunningProcess(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStop: process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})
	ct.StartPM()

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)

	require.Eventually(t, func() bool { return phc2sys.Stops() == 1 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, process.Stopped, phc2sys.State())
}

func TestEvalActions_StartStoppedProcess(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Stopped,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})
	ct.Start()

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)

	assert.Eventually(t, func() bool { return phc2sys.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestEvalActions_StartStopChronyD(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	chronyd := ct.AddProcess(&stubProcess{
		name:  "chronyd",
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssFailoverEventName},
			process.ActionStop:  process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})

	ct.StartPM()

	ct.SendPluginEvent(ntpfailover, generic.GnssFailoverEventName)
	require.Eventually(t, func() bool { return chronyd.Starts() == 1 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 1, chronyd.starts)
	assert.Equal(t, 0, chronyd.stops)
	assert.Equal(t, process.Running, chronyd.state)

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	require.Eventually(t, func() bool { return chronyd.Stops() == 1 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 1, chronyd.starts)
	assert.Equal(t, 1, chronyd.stops)
	assert.Equal(t, process.Stopped, chronyd.state)

	// Do it a second time to make sure it can handle a cycles
	ct.SendPluginEvent(ntpfailover, generic.GnssFailoverEventName)
	require.Eventually(t, func() bool { return chronyd.Starts() == 2 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 2, chronyd.starts)
	assert.Equal(t, 1, chronyd.stops)
	assert.Equal(t, process.Running, chronyd.state)

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	require.Eventually(t, func() bool { return chronyd.Stops() == 2 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 2, chronyd.starts)
	assert.Equal(t, 2, chronyd.stops)
	assert.Equal(t, process.Stopped, chronyd.state)
}

func TestEvalActions_StartNotCheckedWhenRunning(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})
	ct.StartPM()

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	assert.Equal(t, 0, phc2sys.starts)
}

func TestEvalActions_StartOnlyWhenStopped(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	chronyd := ct.AddProcess(&stubProcess{
		name:  "chronyd",
		state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssFailoverEventName},
			process.ActionStop:  process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})
	chronyd.SetState(process.Running)
	ct.pm.process = append(ct.pm.process, chronyd)
	ct.StartPM()

	ct.SendPluginEvent(ntpfailover, generic.GnssFailoverEventName)
	assert.Equal(t, 0, chronyd.starts)
	assert.Equal(t, 0, chronyd.stops)
}

func TestEvalActions_NoActionWithoutCondition(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	stub := ct.AddProcess(&stubProcess{name: event.Ptp4lProcessName, state: process.Running})
	ct.StartPM()

	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	assert.Equal(t, process.Running, stub.state)
}

func TestEvalActions_FailOverStart(t *testing.T) {
	inbound := make(chan event.Event, 4)
	handler := make(chan event.Event, 4)
	phc2sys := &stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
			process.ActionStop:  process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	}

	pm := &ProcessManager{
		process:   []process.Process{phc2sys},
		eventsIn:  inbound,
		eventsOut: handler,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pm.StartProcesses(ctx)
	assert.Equal(t, 0, phc2sys.Starts(), "phc2sys should not start before GNSS recovered")
	inbound <- event.PluginEvent("ntpfailover", generic.GnssRecoveredEventName)
	select {
	case <-handler:
	case <-time.After(2 * time.Second):
		t.Fatal("failover event was not forwarded")
	}
	require.Eventually(t, func() bool {
		return phc2sys.Starts() == 1
	}, 2*time.Second, 10*time.Millisecond, "phc2sys should start after GNSS recovered")
}

func TestEvalActions_FullFailoverFlow(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Running,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
			process.ActionStop:  process.OnPluginEvent{EventName: generic.GnssFailoverEventName},
		},
	})
	chronyd := ct.AddProcess(&stubProcess{
		name:  "chronyd",
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnPluginEvent{EventName: generic.GnssFailoverEventName},
			process.ActionStop:  process.OnPluginEvent{EventName: generic.GnssRecoveredEventName},
		},
	})
	ct.pm.process = append(ct.pm.process, chronyd)
	ct.StartPM()

	// Failover: stop phc2sys + Start chronyd
	ct.SendPluginEvent(ntpfailover, generic.GnssFailoverEventName)
	require.Eventually(t, func() bool { return chronyd.Starts() == 1 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 1, chronyd.starts, "chronyd should be Startd on failover")

	// Simulate phc2sys being stopped
	phc2sys.SetState(process.Stopped)

	// Recovery: start phc2sys + Stop chronyd
	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	assert.Eventually(t, func() bool { return phc2sys.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return chronyd.Stops() == 1 }, 2*time.Second, time.Millisecond)
	assert.Equal(t, 1, chronyd.stops, "chronyd should be Stopped on recovery")
}

func TestForwardEvents_AllStatefulStartsWhenAllConditionsMet(t *testing.T) {
	ct := NewCondiitonsTester(t, event.GM, testTs2phcConfig)
	parent := ct.AddProcess(&stubProcess{
		name: string(event.TS2PHC),
		conds: map[process.Action]process.Condition{
			process.ActionStart: &process.All{Conditions: []process.Condition{
				process.OnProcessUp{Source: event.GPSD},
				process.OnProcessUp{Source: event.GPSPIPE},
			}},
		},
	})
	ct.Start()

	ct.SendProcessStatus(event.GPSD, testTs2phcConfig, PtpProcessUp)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, parent.Starts(), "not yet started with only first condition met")

	ct.SendProcessStatus(event.GPSPIPE, testTs2phcConfig, PtpProcessUp)
	assert.Eventually(t, func() bool { return parent.Starts() == 1 }, 2*time.Second, 10*time.Millisecond, "stateful All starts when all conditions have been met (even at different times)")
}

func TestEvalActions_DelayedPhc2sysStartOnSubSecondOffset(t *testing.T) {
	const count = 3
	ct := NewCondiitonsTester(t, event.OC, testTs2phcConfig)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnStateAndOffsetForCount{
				ClockID:    testTs2phcConfig,
				ConfigName: testTs2phcConfig,
				Source:     event.TS2PHC,
				State:      event.PTP_LOCKED,
				MaxOffset:  1e9,
				Count:      count,
			},
		},
	})
	ct.Start()

	ct.SendOffset(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, 37000000000)
	assert.Equal(t, 0, phc2sys.starts, "large offset should not start phc2sys")

	ct.SendOffset(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, 1000000000)
	assert.Equal(t, 0, phc2sys.starts, "boundary offset should not start phc2sys")

	ct.SendOffset(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, -2000000000)
	assert.Equal(t, 0, phc2sys.starts, "negative super-second offset should not start phc2sys")

	ct.SendOffsetSamples(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, 100000, count)
	assert.Equal(t, 0, phc2sys.starts, "should not start yet, need > count samples")

	ct.SendOffset(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, -5000)
	assert.Eventually(t, func() bool { return phc2sys.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestEvalActions_DelayedPhc2sysWrongStateDoesNotStart(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, testTs2phcConfig)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnStateAndOffsetForCount{
				ClockID:    testTs2phcConfig,
				ConfigName: testTs2phcConfig,
				Source:     event.TS2PHC,
				State:      event.PTP_LOCKED,
				MaxOffset:  1e9,
				Count:      1,
			},
		},
	})
	ct.Start()

	// Sub-second offset but FREERUN state should NOT start phc2sys
	ct.SendOffsetSamples(event.TS2PHC, testTs2phcConfig, event.PTP_FREERUN, 50000, 5)
	assert.Equal(t, 0, phc2sys.starts, "FREERUN state should not start phc2sys regardless of offset")
}

func TestEvalActions_DelayedPhc2sysTBCWaitsForPtp4l(t *testing.T) {
	const cfgName = "ptp4l.0.config"
	ct := NewCondiitonsTester(t, event.OC, cfgName, testTs2phcConfig)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnStateAndOffsetForCount{
				ClockID:    cfgName,
				ConfigName: cfgName,
				Source:     event.PTP4l,
				State:      event.PTP_LOCKED,
				MaxOffset:  1e9,
				Count:      1,
			},
		},
	})
	ct.Start()

	// ts2phc events must not start phc2sys in T-BC
	ct.SendOffsetSamples(event.TS2PHC, testTs2phcConfig, event.PTP_LOCKED, 50000, 3)
	assert.Equal(t, 0, phc2sys.starts, "T-BC phc2sys must not start on ts2phc events")

	// ptp4l events start phc2sys in T-BC
	ct.SendOffsetSamples(event.PTP4l, cfgName, event.PTP_LOCKED, 50000, 3)
	assert.Eventually(t, func() bool { return phc2sys.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestEvalActions_DelayedPhc2sysHAProfile(t *testing.T) {
	master1 := ptp4lConfig
	master2 := testPtp4l1Config
	ct := NewCondiitonsTester(t, event.BC, master1, master2)
	phc2sys := ct.AddProcess(&stubProcess{
		name:  event.Phc2SysProcessName,
		state: process.Created,
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.Any{Conditions: []process.Condition{
				process.OnStateAndOffsetForCount{
					ClockID:    master1,
					ConfigName: master1,
					Source:     event.PTP4l,
					State:      event.PTP_LOCKED,
					MaxOffset:  1e9, Count: 1,
				},
				process.OnStateAndOffsetForCount{
					ClockID:    master2,
					ConfigName: master2, Source: event.PTP4l,
					State: event.PTP_LOCKED, MaxOffset: 1e9, Count: 1,
				},
			}},
		},
	})
	ct.Start()

	ct.SendOffsetSamples(event.PTP4l, master1, event.PTP_LOCKED, 37000000000, 3)
	assert.Equal(t, 0, phc2sys.starts, "large offset from HA-linked profile should not start phc2sys")

	ct.SendOffsetSamples(event.PTP4l, master2, event.PTP_LOCKED, 500000000, 3)
	assert.Eventually(t, func() bool { return phc2sys.Starts() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestPhc2sysOffsetStartCondition_TGM(t *testing.T) {
	profile := ptpv1.PtpProfile{PtpSettings: map[string]string{clockTypeSetting: TGM}}
	c := phc2sysOffsetStartCondition(ptpProcessEnv{runID: 2, clockType: event.GM, nodeProfile: &profile})
	assert.Equal(t, process.OnStateAndOffsetForCount{
		ClockID:    "ts2phc.2.config",
		ConfigName: "ts2phc.2.config",
		Source:     event.TS2PHC,
		State:      event.PTP_LOCKED,
		MaxOffset:  1e9,
		Count:      3,
	}, c)
}

func TestPhc2sysOffsetStartCondition_InferredGM(t *testing.T) {
	c := phc2sysOffsetStartCondition(ptpProcessEnv{runID: 0, clockType: event.GM})
	assert.Equal(t, process.OnStateAndOffsetForCount{
		ClockID:    "ts2phc.0.config",
		ConfigName: "ts2phc.0.config",
		Source:     event.TS2PHC,
		State:      event.PTP_LOCKED,
		MaxOffset:  1e9,
		Count:      3,
	}, c)
}

func TestPhc2sysOffsetStartCondition_TBC(t *testing.T) {
	profile := ptpv1.PtpProfile{PtpSettings: map[string]string{clockTypeSetting: TBC}}
	topology, err := NewProfileTopology([]ptpv1.PtpProfile{profile})
	require.NoError(t, err)
	c := phc2sysOffsetStartCondition(ptpProcessEnv{runID: 0, clockType: event.TBC, nodeProfile: &profile, topology: &topology})
	assert.Equal(t, process.OnStateAndOffsetForCount{
		ClockID:    "ptp4l.0.config",
		ConfigName: "ptp4l.0.config",
		Source:     event.PTP4l,
		State:      event.PTP_LOCKED,
		MaxOffset:  1e9,
		Count:      3,
	}, c)
}

func TestPhc2sysOffsetStartCondition_HA(t *testing.T) {
	master1 := "test-bc-master1"
	master2 := "test-bc-master2"

	profile1 := ptpv1.PtpProfile{Name: &master1}
	profile2 := ptpv1.PtpProfile{Name: &master2}
	haProfile := ptpv1.PtpProfile{
		Phc2sysConf: utils.ToPtr(" "),
		Phc2sysOpts: utils.ToPtr(" "),
		PtpSettings: map[string]string{PTP_HA_IDENTIFIER: master1 + "," + master2,
			clockTypeSetting: TBC,
		}}

	topology, err := NewProfileTopology([]ptpv1.PtpProfile{profile1, profile2, haProfile})
	require.NoError(t, err)

	ct := NewCondiitonsTester(t, event.OC)
	ct.AddProcess(&ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: "ptp4l.0.config"}, nodeProfile: &profile1})
	ct.AddProcess(&ptpProcess{ExecProcess: ExecProcess{name: event.Ptp4lProcessName, configName: "ptp4l.1.config"}, nodeProfile: &profile2})

	c := phc2sysOffsetStartCondition(ct.Env(5, &haProfile, event.TBC, &topology))
	anyCond, ok := c.(process.Any)
	if !assert.True(t, ok, "HA should wrap per-config conditions in Any") {
		return
	}
	assert.Len(t, anyCond.Conditions, 2)
	assert.Equal(t, "ptp4l.0.config", anyCond.Conditions[0].(process.OnStateAndOffsetForCount).ConfigName)
	assert.Equal(t, "ptp4l.1.config", anyCond.Conditions[1].(process.OnStateAndOffsetForCount).ConfigName)
	assert.Equal(t, event.PTP4l, anyCond.Conditions[0].(process.OnStateAndOffsetForCount).Source)
}

func TestTBC_Ts2phcUnlocksThroughProcessManager(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC, ptp4lConfig, "ts2phc.0.config")

	profileName := "test-tbc"
	profile := &ptpv1.PtpProfile{
		Name: &profileName,
		PtpSettings: map[string]string{
			clockTypeSetting: TBC,
		},
		Ts2PhcConf: stringPtr("[global]\n[ts2phc.0.config]\n"),
		Ts2PhcOpts: stringPtr("-s"),
	}

	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)

	realTs2phc, err := NewTs2phcProcess(ct.Env(0, profile, event.TBC, &topology))
	require.NoError(t, err)
	ts2phcStub := ct.AddProcess(realTs2phc)

	ct.StartProcesses()
	assert.Equal(t, 0, ts2phcStub.Starts(), "T-BC ts2phc must not start immediately")

	ct.Start()

	// FREERUN -> must not start
	ct.SendOffset(event.PTP4l, ptp4lConfig, event.PTP_FREERUN, 50000)
	assert.Equal(t, 0, ts2phcStub.Starts(), "must not start on FREERUN")

	// Super-second offset (> 1s) -> must not start
	ct.SendOffset(event.PTP4l, ptp4lConfig, event.PTP_LOCKED, 2000000000)
	assert.Equal(t, 0, ts2phcStub.Starts(), "must not start on super-second offset")

	// 3 in-spec samples (need > 3 samples)
	ct.SendOffsetSamples(event.PTP4l, ptp4lConfig, event.PTP_LOCKED, 10000, 3)
	assert.Equal(t, 0, ts2phcStub.Starts(), "must not start yet, need > 3 samples in window")

	// 4th in-spec sample -> ts2phc unlocks and starts!
	ct.SendOffset(event.PTP4l, ptp4lConfig, event.PTP_LOCKED, 10000)
	assert.Eventually(t, func() bool { return ts2phcStub.Starts() == 1 }, 2*time.Second, 10*time.Millisecond,
		"T-BC ts2phc must unlock and start once ptp4l lock and offset threshold are satisfied")

	assert.Equal(t,
		[]process.StatsRequest{
			{ClockID: ptp4lConfig, Source: event.PTP4l},
		},
		realTs2phc.Conditions()[process.ActionStart].GetStatsRequests(),
		"Incorrect stats requests",
	)
}

func TestTBC_Ts2phcWithPhc2sysUnlocksThroughProcessManager(t *testing.T) {
	for _, tt := range []struct {
		name      string
		samples   int64
		offset    int64
		threshold int64
	}{
		{"one sample, no second debounce", 1, 10, 50},
		{"three samples", 3, 10, 50},
		{"more than the old window capacity", 12, 10, 50},
		{"configured threshold replaces the one-second check", 1, 1500000000, 2000000000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ct := NewCondiitonsTester(t, event.OC, ptp4lConfig, "ts2phc.0.config")
			profileName := "test-tbc-phc2sys"
			profile := &ptpv1.PtpProfile{
				Name:        &profileName,
				PtpSettings: map[string]string{clockTypeSetting: TBC},
				Ts2PhcConf:  stringPtr("[global]\n[ts2phc.0.config]\n"),
				Ts2PhcOpts:  stringPtr("-s"),
				Phc2sysConf: stringPtr("[global]\n"),
				PtpClockThreshold: &ptpv1.PtpClockThreshold{
					SysOffsetInSyncThreshold:    utils.ToPtr(tt.threshold),
					SysOffsetOutOfSyncThreshold: utils.ToPtr(tt.threshold),
					SysOffsetSamples:            utils.ToPtr(tt.samples),
				},
			}
			ct.cm.ConfigureOSClockFilter(osClockFilterConfig(profile))
			topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
			require.NoError(t, err)
			realTs2phc, err := NewTs2phcProcess(ct.Env(0, profile, event.TBC, &topology))
			require.NoError(t, err)
			ts2phcStub := ct.AddProcess(realTs2phc)
			ct.StartProcesses()
			ct.StartCM()
			assert.Zero(t, ts2phcStub.Starts())

			// The independent ptp4l offset-window condition remains in place.
			ct.SendOffsetSamples(event.PTP4l, ptp4lConfig, event.PTP_LOCKED, 10000, 5)
			assert.Zero(t, ts2phcStub.Starts(), "still waiting for phc2sys")
			ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_HOLDOVER, tt.offset)
			assert.Zero(t, ts2phcStub.Starts(), "HOLDOVER is not ready")
			for i := int64(1); i <= tt.samples; i++ {
				ct.SendOffset(event.PHC2SYS, ptp4lConfig, event.PTP_LOCKED, tt.offset)
				if i < tt.samples {
					assert.Zero(t, ts2phcStub.Starts(), "raw LOCKED must not bypass the configured filter")
				}
			}
			require.Eventually(t, func() bool { return ts2phcStub.Starts() == 1 }, time.Second, time.Millisecond,
				"the settling sample must start ts2phc without an additional offset-window check")
			requests := realTs2phc.Conditions()[process.ActionStart].GetStatsRequests()
			assert.Equal(t, []process.StatsRequest{
				{ClockID: ptp4lConfig, Source: event.PTP4l},
				{ClockID: ptp4lConfig, Source: event.PHC2SYS},
			}, requests)
			stats := ct.pm.latestStats
			assert.Equal(t, event.PTP_LOCKED, stats.States[ptp4lConfig][event.PHC2SYS])
			assert.Nil(t, stats.Windows[ptp4lConfig][event.PHC2SYS])
		})
	}
}

func TestUnlock_TBC_Phc2sys(t *testing.T) {
	ct := NewCondiitonsTester(t, event.TBC, ptp4lConfig)

	profileName := "test-tbc-phc2sys"
	profile := &ptpv1.PtpProfile{
		Name: &profileName,
		PtpSettings: map[string]string{
			clockTypeSetting: TBC,
		},
		Phc2sysConf: stringPtr("[global]\n"),
		Phc2sysOpts: stringPtr("-a -r"),
	}
	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)

	realPhc2sys, err := NewPhc2sysProcess(ct.Env(0, profile, event.TBC, &topology))
	require.NoError(t, err)
	stub := ct.AddProcess(realPhc2sys)

	ct.StartProcesses()
	assert.Equal(t, 0, stub.Starts(), "T-BC phc2sys must not start immediately")

	ct.Start()

	// FREERUN -> stays 0
	ct.SendOffset(event.PTP4l, ptp4lConfig, event.PTP_FREERUN, 50000)
	assert.Equal(t, 0, stub.Starts())

	// Large offset -> stays 0
	ct.SendOffset(event.PTP4l, ptp4lConfig, event.PTP_LOCKED, 2000000000)
	assert.Equal(t, 0, stub.Starts())

	// 5 in-spec samples (> 3) -> unlocks!
	ct.SendOffsetSamples(event.PTP4l, ptp4lConfig, event.PTP_LOCKED, 10000, 5)
	assert.Eventually(t, func() bool { return stub.Starts() == 1 }, 2*time.Second, 10*time.Millisecond,
		"T-BC phc2sys must unlock and start once ptp4l lock is confirmed")
}

func TestUnlock_TGM_Phc2sys(t *testing.T) {
	ct := NewCondiitonsTester(t, event.GM, "ts2phc.0.config")

	profileName := "test-tgm-phc2sys"
	profile := &ptpv1.PtpProfile{
		Name: &profileName,
		PtpSettings: map[string]string{
			clockTypeSetting: TGM,
		},
		Phc2sysConf: stringPtr("[global]\n"),
		Phc2sysOpts: stringPtr("-a -r"),
	}

	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)
	realPhc2sys, err := NewPhc2sysProcess(ct.Env(0, profile, event.GM, &topology))
	require.NoError(t, err)
	stub := ct.AddProcess(realPhc2sys)

	ct.StartProcesses()
	assert.Equal(t, 0, stub.Starts(), "T-GM phc2sys must not start immediately")

	ct.Start()

	// FREERUN -> stays 0
	ct.SendOffset(event.TS2PHC, "ts2phc.0.config", event.PTP_FREERUN, 50000)
	assert.Equal(t, 0, stub.Starts())

	// 5 in-spec samples (> 3) -> unlocks!
	ct.SendOffsetSamples(event.TS2PHC, "ts2phc.0.config", event.PTP_LOCKED, 10000, 5)
	assert.Eventually(t, func() bool { return stub.Starts() == 1 }, 2*time.Second, 10*time.Millisecond,
		"T-GM phc2sys must unlock and start once ts2phc lock is confirmed")
}

func TestUnlock_Failover_Phc2sysAndChronyd(t *testing.T) {
	ct := NewCondiitonsTester(t, event.GM, "ts2phc.0.config")

	profileName := "test-failover"
	profile := &ptpv1.PtpProfile{
		Plugins: map[string]*v1.JSON{
			ntpfailover: {
				Raw: []byte("true"),
			},
		},
		Name: &profileName,
		PtpSettings: map[string]string{
			clockTypeSetting: TGM,
		},
		Phc2sysConf: stringPtr("[global]\n"),
		Phc2sysOpts: stringPtr("-a -r"),
		ChronydConf: stringPtr("[global]\n"),
		ChronydOpts: stringPtr("-s"),
	}

	topology, err := NewProfileTopology([]ptpv1.PtpProfile{*profile})
	require.NoError(t, err)
	realPhc2sys, err := NewPhc2sysProcess(ct.Env(0, profile, event.GM, &topology))
	require.NoError(t, err)
	realChronyd, err := NewChronydProcess(ct.Env(0, profile, event.GM, &topology))
	require.NoError(t, err)

	phc2sysStub := ct.AddProcess(realPhc2sys)
	chronydStub := ct.AddProcess(realChronyd)

	ct.StartPM()

	// Failover event triggers stop on phc2sys
	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	require.Eventually(t, func() bool { return phc2sysStub.Starts() == 1 }, 2*time.Second, time.Millisecond)

	// Recovery event triggers start on phc2sys
	ct.SendPluginEvent(ntpfailover, generic.GnssRecoveredEventName)
	assert.Eventually(t, func() bool { return phc2sysStub.Starts() == 1 }, 2*time.Second, 10*time.Millisecond,
		"phc2sys must start when gnss_recovered event arrives")

	assert.NotNil(t, chronydStub.Conditions()[process.ActionStart])
	assert.NotNil(t, chronydStub.Conditions()[process.ActionStop])
}

func TestReconcileWaiting_StartsWaiterWhenSourceAlreadyUp(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: ptp4lConfig},
		},
	}
	ptp4l := ct.AddProcess(&stubProcess{name: string(event.PTP4l), cfgName: ptp4lConfig, state: process.Running, deps: []process.Process{pmc}})
	ct.AddProcess(pmc)

	// No up event is ever sent: the waiter missed the transient event.
	ct.pm.reconcileWaiting(ct.ctx)

	assert.Equal(t, 1, pmc.Starts(), "stranded pmc must be started by reconcile")
	assert.Equal(t, 0, ptp4l.Starts())
}

func TestReconcileWaiting_DoesNotStartWhenSourceDown(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: ptp4lConfig},
		},
	}
	ct.AddProcess(&stubProcess{name: string(event.PTP4l), cfgName: ptp4lConfig, state: process.Dead, deps: []process.Process{pmc}})
	ct.AddProcess(pmc)

	ct.pm.reconcileWaiting(ct.ctx)

	assert.Equal(t, 0, pmc.Starts())
}

func TestReconcileWaiting_WrongConfigNotStarted(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: "ptp4l.0.config"},
		},
	}
	ct.AddProcess(&stubProcess{name: string(event.PTP4l), state: process.Running, deps: []process.Process{pmc}, cfgName: "ptp4l.1.config"})
	ct.AddProcess(pmc)

	ct.pm.reconcileWaiting(ct.ctx)

	assert.Equal(t, 0, pmc.Starts(), "pmc for ptp4l.0.config must not start while only ptp4l.1.config is up")
}

func TestReconcileWaiting_TickerRecoversStrandedWaiter(t *testing.T) {
	ct := NewCondiitonsTester(t, event.OC)
	ct.pm.clockMgr = nil
	ct.pm.statsIn = nil // Exercise the periodic fallback without pushed clock snapshots.
	pmc := &stubProcess{
		name: "pmc",
		conds: map[process.Action]process.Condition{
			process.ActionStart: process.OnProcessUp{Source: event.PTP4l, ConfigName: ptp4lConfig},
		},
	}
	ct.AddProcess(&stubProcess{name: string(event.PTP4l), cfgName: ptp4lConfig, state: process.Running, deps: []process.Process{pmc}})
	ct.AddProcess(pmc)

	ct.StartPM()

	assert.Eventually(t, func() bool { return pmc.Starts() == 1 },
		waitingProcessReconcileInterval+5*time.Second, 50*time.Millisecond,
		"event loop reconcile ticker must recover a waiter that missed the up event")
}
