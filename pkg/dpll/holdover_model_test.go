package dpll

import (
	"math"
	"testing"
	"time"

	"github.com/k8snetworkplumbingwg/linuxptp-daemon/pkg/event"
	"github.com/stretchr/testify/require"
)

func TestLinearHoldoverModelUnitsAndRounding(t *testing.T) {
	t.Parallel()
	model, err := NewLinearHoldoverModel(100, 100*time.Second)
	require.NoError(t, err)
	for _, sample := range []struct {
		elapsed time.Duration
		offset  int64
	}{
		{0, 0}, {1499 * time.Millisecond, 1}, {1500 * time.Millisecond, 2},
		{100 * time.Second, 100}, {100100 * time.Millisecond, 100}, {101 * time.Second, 101},
	} {
		offset, estimateErr := model.Estimate(sample.elapsed)
		require.NoError(t, estimateErr)
		require.Equal(t, sample.offset, offset)
	}
}

func TestLinearHoldoverModelInvalidInputs(t *testing.T) {
	t.Parallel()
	for _, sample := range []struct {
		maxOffset uint64
		timeout   time.Duration
	}{{0, time.Second}, {100, 0}, {100, -time.Second}} {
		_, err := NewLinearHoldoverModel(sample.maxOffset, sample.timeout)
		require.Error(t, err)
	}
	model, err := NewLinearHoldoverModel(math.MaxUint64, time.Nanosecond)
	require.NoError(t, err)
	_, err = model.Estimate(time.Second)
	require.Error(t, err)
	_, err = model.Estimate(-time.Second)
	require.Error(t, err)
}

func TestOscillatorHoldoverModel(t *testing.T) {
	const maxOffsetNS, fourHourTimeoutSeconds = 1500, 4 * 60 * 60
	for _, sample := range []struct {
		aging   float64
		elapsed time.Duration
		offset  int64
	}{
		{0, 0, 10},
		{0, time.Hour, 385},
		{0, 4*time.Hour - 96*time.Second, 1500},
		{0, 4 * time.Hour, 1510},
		{0.3, 0, 10},
		{0.3, 4 * time.Hour, 395},
		{0.3, 8 * time.Hour, 1500},
	} {
		model, err := GetHoldoverModel(maxOffsetNS, fourHourTimeoutSeconds, sample.aging)
		require.NoError(t, err)
		offset, err := model.Estimate(sample.elapsed)
		require.NoError(t, err)
		require.Equal(t, sample.offset, offset)
	}

	for _, aging := range []float64{-0.3, math.NaN(), math.Inf(1)} {
		_, err := GetHoldoverModel(maxOffsetNS, fourHourTimeoutSeconds, aging)
		require.Error(t, err)
	}
	model, err := GetHoldoverModel(maxOffsetNS, fourHourTimeoutSeconds, math.MaxFloat64)
	require.NoError(t, err)
	_, err = model.Estimate(-time.Second)
	require.Error(t, err)
	_, err = model.Estimate(8 * time.Hour)
	require.Error(t, err)
}

func TestOscillatorHoldoverReportsModelOnEntryAndUpdate(t *testing.T) {
	model, err := GetHoldoverModel(1500, 8*60*60, 0.3)
	require.NoError(t, err)
	option, err := WithHoldoverModel(model)
	require.NoError(t, err)

	for _, mode := range []event.ClockType{event.GM, event.TBC} {
		t.Run(string(mode), func(t *testing.T) {
			d := newEstimatorDPLL(t, mode, option)
			d.stopHoldover()
			d.state = event.PTP_LOCKED
			d.phaseStatus, d.frequencyStatus = DPLL_HOLDOVER, DPLL_HOLDOVER
			d.LocalHoldoverTimeout = 8 * 60 * 60
			d.MaxInSpecOffset = 500
			d.LocalMaxHoldoverOffSet = 1500
			events := make(chan event.Event, 8)
			d.processConfig.EventChannel = events
			t.Cleanup(func() { stopTGMTestHoldover(d) })

			d.Lock()
			d.stateDecision()
			// Drive elapsed time explicitly after checking the entry event.
			d.stopHoldover()
			d.holdoverStop = make(chan struct{})
			stop := d.holdoverStop
			d.Unlock()
			require.NotEmpty(t, events)
			entry := (<-events).Data.(*event.DPLLData)
			require.Equal(t, event.PTP_HOLDOVER, entry.State)
			require.EqualValues(t, 10, *entry.Offset)

			require.False(t, d.advanceHoldover(stop, 4*time.Hour))
			update := (<-events).Data.(*event.DPLLData)
			require.EqualValues(t, 395, *update.Offset)

			d.Lock()
			d.phaseOffset = 3 // A new hardware phase sample must not replace the estimate.
			d.stateDecision()
			d.Unlock()
			notification := (<-events).Data.(*event.DPLLData)
			require.EqualValues(t, 395, *notification.Offset)
		})
	}
}
