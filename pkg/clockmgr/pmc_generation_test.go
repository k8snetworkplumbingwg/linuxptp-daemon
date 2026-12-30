//go:build unittests

package clockmgr

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/clock"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	parserconstants "github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/parser/constants"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/pmc"
	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/utils"
	"github.com/stretchr/testify/require"
)

type managedSinkClock struct {
	clock.Clock
	sink func(context.Context, event.Event) error
}

func (owned *managedSinkClock) SetManagedEventSink(sink func(context.Context, event.Event) error) {
	owned.sink = sink
}

func TestManagedCompletionCapturesProfileGeneration(t *testing.T) {
	events := make(chan event.Event, 1)
	manager := Init("generation", events, nil, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := &event.ProfileGeneration{GenerationID: 1, Context: ctx}
	manager.SetProfileGeneration(old)
	base, err := clock.NewBC("profile", false, event.PtpClockThreshold{})
	require.NoError(t, err)
	owned := &managedSinkClock{Clock: base}
	require.NoError(t, manager.AddClock(owned))
	manager.SetProfileGeneration(&event.ProfileGeneration{GenerationID: 2, Context: context.Background()})
	require.NoError(t, owned.sink(context.Background(), event.Event{Source: event.PTP4l, CfgName: "profile", Data: &event.OffsetData{State: event.PTP_LOCKED}}))
	completion := <-events
	require.Equal(t, uint64(1), completion.ProfileGenerationID)
	manager.ProcessEvent(completion)
	require.Equal(t, event.PTP_NOTSET, base.GetState())
	cancel()
	require.ErrorIs(t, owned.sink(context.Background(), event.Event{}), context.Canceled)
	require.Empty(t, events)
}

func TestManagedCompletionCancellationReleasesBlockedQueue(t *testing.T) {
	for _, cause := range []string{"worker", "profile"} {
		t.Run(cause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := Init("generation", make(chan event.Event), nil, nil, nil, nil)
				profile, retire := context.WithCancel(context.Background())
				defer retire()
				manager.SetProfileGeneration(&event.ProfileGeneration{GenerationID: 1, Context: profile})
				base, err := clock.NewBC("profile", false, event.PtpClockThreshold{})
				require.NoError(t, err)
				owned := &managedSinkClock{Clock: base}
				require.NoError(t, manager.AddClock(owned))
				worker, cancel := context.WithCancel(context.Background())
				defer cancel()
				finished := make(chan error, 1)
				go func() { finished <- owned.sink(worker, event.Event{}) }()
				synctest.Wait()
				require.Empty(t, finished)
				if cause == "worker" {
					cancel()
				} else {
					retire()
				}
				synctest.Wait()
				require.ErrorIs(t, <-finished, context.Canceled)
			})
		})
	}
}

func TestManagedRetirementDrainsSourceLossBeforeReplacement(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "remove", true: "replace"}[replace], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := Init("drain", make(chan event.Event, 100), nil, nil, nil, nil)
				owned, err := clock.NewTBC("profile", func() int { return 37 }, &pmc.MockClient{}, "controlled")
				require.NoError(t, err)
				require.NoError(t, manager.AddClock(owned))
				release := make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				defer func() { finish(); manager.RemoveAllClocks() }()
				calls := make(chan bool, 10)
				generation, err := manager.ConfigureSourceQualification("profile", []string{"tr0"}, utils.QualificationConfig{QualifiedThreshold: 100, DisqualifiedThreshold: 200, QualifiedSamples: 1, DisqualifiedSamples: 1}, func(qualified bool) error {
					calls <- qualified
					<-release
					return nil
				})
				require.NoError(t, err)
				observation := event.Event{Source: event.PTP4l, CfgName: "profile", IFace: "tr0", Data: &event.PTPSourceObservation{Generation: generation, PortRole: utils.ToPtr(parserconstants.PortRoleSlave)}}
				manager.ProcessEvent(observation)
				synctest.Wait()
				require.False(t, <-calls)
				observation.Data = &event.PTPSourceObservation{Generation: generation, ServoState: "s2", Offset: 10}
				manager.ProcessEvent(observation)
				observation.Data = &event.PTPSourceObservation{Generation: generation, SourceLost: true}
				manager.ProcessEvent(observation)
				replacement, err := clock.NewGM("profile", func() int { return 37 }, &pmc.MockClient{})
				require.NoError(t, err)
				defer func() { <-replacement.StopManagedWorkers() }()
				finished := make(chan error, 1)
				go func() {
					if replace {
						finished <- manager.AddClock(replacement)
					} else {
						manager.RemoveAllClocks()
						finished <- nil
					}
				}()
				synctest.Wait()
				require.Empty(t, finished, "retirement must join the blocked source action")
				manager.ProcessEvent(event.Event{Source: event.PTP4l, CfgName: "unrelated"})
				manager.clockManagementMu.Lock()
				registered := manager.GetClock("profile")
				manager.clockManagementMu.Unlock()
				require.Nil(t, registered, "replacement cannot be exposed before the old source actions finish")
				finish()
				synctest.Wait()
				require.NoError(t, <-finished)
				require.False(t, <-calls, "queued loss must finish")
				require.Empty(t, calls, "queued enable must not run during retirement")
			})
		})
	}
}
