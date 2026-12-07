package dpll

import (
	"testing"
	"testing/synctest"
	"time"

	fbprotocol "github.com/facebook/time/ptp/protocol"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/ipc"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	"github.com/stretchr/testify/require"
)

func TestReviewFirstQualityReachesClockConsumers(t *testing.T) {
	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		t.Run(string(mode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				option, err := WithHoldoverModel(holdoverModelFunc(func(time.Duration) (int64, error) { return 80, nil }))
				require.NoError(t, err)
				dpll := newEstimatorDPLL(t, mode, option)
				defer finishReviewHoldover(dpll)
				dpll.processConfig.ConfigName = "ptp4l.entry.config"
				events := make(chan event.Event, 64)
				dpll.processConfig.EventChannel = events
				client := &pmc.MockClient{}
				var consumer clock.Clock
				var boundaryClock *clock.TBC
				wantClass := fbprotocol.ClockClass(140)
				if mode == event.GM {
					consumer, err = clock.NewGM(dpll.ConfigName(), func() int { return 37 }, client)
				} else {
					var bc *clock.TBC
					bc, err = clock.NewTBC(dpll.ConfigName(), func() int { return 37 }, client, "ptp4l.controlled.config")
					if err == nil {
						bc.SetConfiguredLeadingInterface(dpll.iface)
					}
					consumer, wantClass = bc, 165
					boundaryClock = bc
				}
				require.NoError(t, err)
				var messages []ipc.Message
				loopback := make(chan event.Event, 64)
				consumer.SetEventLoopbackFunc(func(incoming event.Event) { loopback <- incoming })
				consumer.SetOsClock(&clock.OsClock{State: event.PTP_NOTSET})
				consumer.SetIPC(func(message ipc.Message) { messages = append(messages, message) })
				if boundaryClock != nil {
					generation, configureErr := boundaryClock.ConfigureSourceQualification([]string{dpll.iface}, utils.QualificationConfig{QualifiedThreshold: 40, DisqualifiedThreshold: 100, QualifiedSamples: 1, DisqualifiedSamples: 1}, nil)
					require.NoError(t, configureErr)
					incoming := event.Event{Source: event.PTP4l, CfgName: dpll.ConfigName(), IFace: dpll.iface, ClockType: mode}
					boundaryClock.ObserveSource(incoming, &event.PTPSourceObservation{Generation: generation, PortRole: utils.ToPtr(parserconstants.PortRoleSlave)})
					boundaryClock.ObserveSource(incoming, &event.PTPSourceObservation{Generation: generation, ServoState: "s2", Offset: 5})
				}
				for index := range event.WindowSize + 2 {
					incoming := event.Event{Source: event.PTP4l, CfgName: dpll.ConfigName(), IFace: dpll.iface, ClockType: mode, Time: time.Now().UnixMilli() - 100 + int64(index), Data: &event.OffsetData{State: event.PTP_LOCKED, Offset: 5}}
					if mode == event.GM {
						incoming.Source, incoming.Data = event.GNSS, &event.GNSSData{GPSStatus: 3}
						consumer.AddEvent(incoming)
						incoming.Source, incoming.Data = event.TS2PHC, &event.OffsetData{State: event.PTP_LOCKED, Offset: 5}
					}
					consumer.AddEvent(incoming)
					incoming.Source, incoming.Data = event.DPLL, &event.DPLLData{State: event.PTP_LOCKED, Offset: utils.ToPtr[int64](5), LeadingSource: true, InSyncConditionTimes: 1, InSyncConditionThreshold: 100, ToFreeRunThreshold: 100, MaxInSpecOffset: 40}
					consumer.AddEvent(incoming)
				}
				synctest.Wait()
				for len(loopback) > 0 {
					consumer.AddEvent(<-loopback)
				}
				synctest.Wait()
				require.Equal(t, event.PTP_LOCKED, consumer.GetState())
				before := len(client.SnapshotSetCalls())
				messages = nil
				dpll.Lock()
				dpll.phaseStatus, dpll.frequencyStatus = DPLL_HOLDOVER, DPLL_HOLDOVER
				dpll.stopHoldover()
				dpll.stateDecision()
				dpll.Unlock()
				first := <-events
				result := consumer.AddEvent(first)
				require.Equal(t, event.PTP_HOLDOVER, result.State)
				require.Equal(t, wantClass, result.ClockClass, "the first externally consumed transition already has degraded quality")
				synctest.Wait()
				calls := client.SnapshotSetCalls()[before:]
				settings := 0
				for _, call := range calls {
					if call.GMSettings != nil {
						require.Equal(t, wantClass, call.GMSettings.ClockQuality.ClockClass)
						settings++
					}
				}
				wantSettings := 1
				require.Equal(t, wantSettings, settings)
				found := false
				for _, message := range messages {
					if value, ok := message.Values.(ipc.ClockClassValue); ok && value.ClockClass == uint8(wantClass) {
						found = true
					}
				}
				require.True(t, found, "first degraded class reaches the existing IPC path")
			})
		})
	}
}
