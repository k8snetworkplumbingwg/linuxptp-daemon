package dpll

import (
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	nl "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/dpll-netlink"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/process"
	"github.com/stretchr/testify/require"
)

func finishReviewHoldover(dpll *DpllConfig) {
	dpll.Lock()
	dpll.closing = true
	dpll.stopHoldover()
	dpll.Unlock()
	synctest.Wait()
}

func TestReviewInitialHoldoverQuality(t *testing.T) {
	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		t.Run(string(mode), func(t *testing.T) {
			for _, sample := range []struct {
				name     string
				offset   int64
				err      error
				out      bool
				terminal bool
				disabled bool
			}{
				{name: "genuine zero"},
				{name: "in spec equality", offset: 40},
				{name: "degraded first sample", offset: 80, out: true},
				{name: "terminal equality", offset: 100, out: true},
				{name: "terminal first sample", offset: 101, out: true, terminal: true},
				{name: "negative model", offset: -1, out: true, terminal: true},
				{name: "model error", err: errors.New("model unavailable"), out: true, terminal: true},
				{name: "timeout disabled", terminal: true, disabled: true},
			} {
				t.Run(sample.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var ages []time.Duration
						option, err := WithHoldoverModel(holdoverModelFunc(func(age time.Duration) (int64, error) {
							ages = append(ages, age)
							return sample.offset, sample.err
						}))
						require.NoError(t, err)
						dpll := newEstimatorDPLL(t, mode, option)
						defer finishReviewHoldover(dpll)
						events := make(chan event.Event, 64)
						dpll.processConfig.EventChannel = events
						dpll.state = event.PTP_LOCKED
						dpll.phaseStatus, dpll.frequencyStatus = DPLL_HOLDOVER, DPLL_HOLDOVER
						if sample.disabled {
							dpll.LocalHoldoverTimeout = 0
						}
						dpll.Lock()
						dpll.stopHoldover()
						dpll.stateDecision()
						dpll.Unlock()
						first := <-events
						data := first.Data.(*event.DPLLData)
						wantState, wantOffset := event.PTP_HOLDOVER, sample.offset
						if sample.terminal {
							wantState, wantOffset = event.PTP_FREERUN, FaultyPhaseOffset
						}
						require.Equal(t, wantState, data.State)
						require.Equal(t, sample.out, data.OutOfSpec)
						require.Equal(t, wantOffset, *data.Offset)
						require.True(t, data.SourceLost)
						require.Equal(t, mode, first.ClockType)
						if sample.disabled {
							require.Empty(t, ages)
						} else {
							require.Equal(t, []time.Duration{0}, ages)
						}
						synctest.Wait()
						for len(events) > 0 {
							data = (<-events).Data.(*event.DPLLData)
							require.Equal(t, wantState, data.State)
							require.Equal(t, sample.out, data.OutOfSpec)
							require.Equal(t, wantOffset, *data.Offset, "worker must not publish pre-tick defaults")
						}
						dpll.RLock()
						active := dpll.holdoverStop != nil
						dpll.RUnlock()
						require.Equal(t, !sample.terminal, active)
					})
				})
			}
		})
	}
}

func TestReviewNoPhaseRecoveryHandoff(t *testing.T) {
	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		for _, scenario := range []string{"renewed loss", "stable recovery", "Stop", "closed channel", "closing", "hardware freerun", "hardware invalid", "hardware unknown"} {
			t.Run(string(mode)+"/"+scenario, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					dpll := newEstimatorDPLL(t, mode)
					defer finishReviewHoldover(dpll)
					dpll.flags = FlagNoPhaseOffset
					dpll.LocalHoldoverTimeout = 3
					dpll.processState = process.Running
					dpll.stopCh = make(chan struct{})
					dpll.holdoverStop = make(chan struct{})

					stop := dpll.holdoverStop
					entered, done := make(chan struct{}), make(chan struct{})
					dpll.Lock()
					go func() {
						close(entered)
						dpll.holdover(stop)
						close(done)
					}()
					<-entered
					dpll.phaseStatus, dpll.frequencyStatus = DPLL_LOCKED_HO_ACQ, DPLL_LOCKED_HO_ACQ
					dpll.stateDecision()
					if scenario != "stable recovery" {
						dpll.phaseStatus, dpll.frequencyStatus = DPLL_HOLDOVER, DPLL_HOLDOVER
						dpll.stateDecision()
					}
					switch scenario {
					case "closed channel":
						dpll.stopHoldover()
					case "closing":
						dpll.closing = true
						dpll.stopHoldover()
					case "hardware freerun", "hardware invalid", "hardware unknown":
						status := map[string]int64{"hardware freerun": DPLL_FREERUN, "hardware invalid": DPLL_INVALID, "hardware unknown": DPLL_UNKNOWN}[scenario]
						dpll.phaseStatus, dpll.frequencyStatus = status, status
						dpll.stateDecision()
					}
					dpll.Unlock()
					if scenario == "Stop" {
						require.NoError(t, dpll.Stop())
					}
					synctest.Wait()
					time.Sleep(time.Second)
					synctest.Wait()
					select {
					case <-done:
					default:
						t.Fatal("old worker did not retire")
					}
					if scenario == "renewed loss" {
						dpll.RLock()
						state, active := dpll.state, dpll.holdoverStop != nil
						dpll.RUnlock()
						require.Equal(t, event.PTP_HOLDOVER, state)
						require.True(t, active, "renewed hardware loss needs no further notification")
						time.Sleep(3 * time.Second)
						synctest.Wait()
						dpll.RLock()
						state, inSpec, offset := dpll.state, dpll.inSpec, dpll.phaseOffset
						dpll.RUnlock()
						require.Equal(t, event.PTP_FREERUN, state, "legacy hard timeout remains enforced")
						require.False(t, inSpec)
						require.Equal(t, int64(FaultyPhaseOffset), offset)
					} else {
						dpll.RLock()
						active := dpll.holdoverStop != nil
						dpll.RUnlock()
						require.False(t, active)
						if scenario == "stable recovery" {
							time.Sleep(3 * time.Second)
							synctest.Wait()
							dpll.RLock()
							state, inSpec := dpll.state, dpll.inSpec
							dpll.RUnlock()
							require.Equal(t, event.PTP_LOCKED, state)
							require.True(t, inSpec)
						}
					}
				})
			})
		}
	}
}

func TestReviewLegacyClosePreservesHardwareFault(t *testing.T) {
	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		t.Run(string(mode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dpll := newEstimatorDPLL(t, mode)
				defer finishReviewHoldover(dpll)
				dpll.flags = FlagNoPhaseOffset
				dpll.phaseStatus, dpll.frequencyStatus = DPLL_HOLDOVER, DPLL_HOLDOVER
				dpll.holdoverStop = make(chan struct{})

				stop := dpll.holdoverStop
				go dpll.holdover(stop)
				synctest.Wait()
				dpll.Lock()
				dpll.stopHoldover()
				dpll.phaseStatus, dpll.frequencyStatus = DPLL_FREERUN, DPLL_FREERUN
				dpll.stateDecision()
				dpll.Unlock()
				synctest.Wait()
				require.Nil(t, dpll.holdoverStop)
				require.Equal(t, event.PTP_FREERUN, dpll.state)
				require.False(t, dpll.inSpec, "retiring close handler cannot restore a revoked qualification")
			})
		})
	}
}

func TestReviewInitialEstimateCannotUndoRecovery(t *testing.T) {
	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		t.Run(string(mode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, release := make(chan struct{}), make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				defer finish()
				ages := make(chan time.Duration, 1)
				option, err := WithHoldoverModel(holdoverModelFunc(func(age time.Duration) (int64, error) {
					ages <- age
					close(started)
					<-release
					return 80, nil
				}))
				require.NoError(t, err)
				dpll := newEstimatorDPLL(t, mode, option)
				defer func() {
					finish()
					finishReviewHoldover(dpll)
				}()
				events := make(chan event.Event, 64)
				dpll.processConfig.EventChannel = events
				dpll.devices = []*nl.DoDeviceGetReply{{ID: 1, ClockID: dpll.clockId, Type: nl.DpllTypePPS}}
				dpll.Lock()
				dpll.stopHoldover()
				dpll.state = event.PTP_LOCKED
				dpll.phaseStatus, dpll.frequencyStatus = DPLL_HOLDOVER, DPLL_HOLDOVER
				dpll.stateDecision()
				dpll.Unlock()
				<-started
				require.Empty(t, dpll.processConfig.EventChannel, "no default event can precede assessment")
				dpll.applyStateUpdate([]*nl.DoDeviceGetReply{
					{ClockID: dpll.clockId, Type: nl.DpllTypePPS, LockStatus: DPLL_LOCKED},
					{ClockID: dpll.clockId, Type: nl.DpllTypeEEC, LockStatus: DPLL_LOCKED},
				}, []*nl.PinInfo{{ClockID: dpll.clockId, ParentDevice: []nl.PinParentDevice{{ParentID: 1, State: nl.PinStateConnected, Direction: nl.PinDirectionInput, PhaseOffset: 3 * nl.DpllPhaseOffsetDivider * 1000}}}})
				require.Equal(t, event.PTP_LOCKED, dpll.PTPState())
				finish()
				synctest.Wait()
				require.Equal(t, time.Duration(0), <-ages)
				require.Len(t, dpll.processConfig.EventChannel, 1, "only recovery can publish after canceling the initial model")
				sample := (<-events).Data.(*event.DPLLData)
				require.Equal(t, event.PTP_LOCKED, sample.State)
				require.Equal(t, int64(3), *sample.Offset)
			})
		})
	}
}
