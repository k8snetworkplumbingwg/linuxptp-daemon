package dpll

import (
	"fmt"
	"math"
	"reflect"
	"time"
)

// HoldoverModel estimates nonnegative nanosecond error from episode elapsed time.
type HoldoverModel interface {
	Estimate(elapsed time.Duration) (offsetNS int64, err error)
}

// Option configures a DPLL instance before it starts monitoring.
type Option func(*DpllConfig)

// WithHoldoverModel supplies an immutable estimator to a DPLL holdover worker.
func WithHoldoverModel(model HoldoverModel) (Option, error) {
	if err := validateHoldoverModel(model); err != nil {
		return nil, err
	}
	return func(d *DpllConfig) { d.holdoverModel = model }, nil
}

func validateHoldoverModel(model HoldoverModel) error {
	if model == nil {
		return fmt.Errorf("nil holdover model")
	}
	value := reflect.ValueOf(model)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if value.IsNil() {
			return fmt.Errorf("nil holdover model")
		}
	}
	return nil
}

type linearHoldoverModel struct {
	slope float64
}

type oscillatorHoldoverModel struct {
	slope     float64 // ns/s
	halfAging float64 // ns/s²
}

const oscillatorHoldoverT0 = 10 // ns

func defaultHoldoverModel(maxOffsetNS, timeoutSeconds uint64) linearHoldoverModel {
	if timeoutSeconds == 0 {
		return linearHoldoverModel{}
	}
	return linearHoldoverModel{slope: float64(maxOffsetNS) / float64(timeoutSeconds)}
}

func (model linearHoldoverModel) inSpecTimer(maxInSpecOffsetNS uint64) int64 {
	if model.slope == 0 {
		return 0
	}
	return int64(math.Round(float64(maxInSpecOffsetNS) / model.slope))
}

// NewLinearHoldoverModel creates a bounded linear estimate from positive limits.
func NewLinearHoldoverModel(maxOffsetNS uint64, timeout time.Duration) (HoldoverModel, error) {
	if maxOffsetNS == 0 || timeout <= 0 {
		return nil, fmt.Errorf("linear holdover requires positive offset and timeout")
	}
	return linearHoldoverModel{slope: float64(maxOffsetNS) / timeout.Seconds()}, nil
}

// GetHoldoverModel fits positive oscillator aging to the 8-hour module's rating,
// or a linear model with a slope of maxOffsetNS / timeoutSeconds for zero aging.
func GetHoldoverModel(maxOffsetNS, timeoutSeconds uint64, agingPPBPerDay float64) (HoldoverModel, error) {
	if agingPPBPerDay < 0 || math.IsNaN(agingPPBPerDay) || math.IsInf(agingPPBPerDay, 0) {
		return nil, fmt.Errorf("oscillator aging must be finite and nonnegative")
	}
	if agingPPBPerDay == 0 {
		linear := defaultHoldoverModel(maxOffsetNS, timeoutSeconds)
		return oscillatorHoldoverModel{slope: linear.slope}, nil
	}
	const ratedSeconds = 8 * 60 * 60
	const ratedOffsetNS = 1500
	// One ppb is one ns/s. Convert the aging rate from per day to per second.
	halfAging := agingPPBPerDay / (2 * 86400)
	agingOffsetNS := halfAging * ratedSeconds * ratedSeconds
	slope := max(0, (ratedOffsetNS-oscillatorHoldoverT0-agingOffsetNS)/ratedSeconds)
	return oscillatorHoldoverModel{slope: slope, halfAging: halfAging}, nil
}

func (model linearHoldoverModel) Estimate(elapsed time.Duration) (int64, error) {
	if elapsed < 0 {
		return 0, fmt.Errorf("negative holdover elapsed time: %s", elapsed)
	}
	return roundHoldoverOffset(model.slope * elapsed.Seconds())
}

func (model oscillatorHoldoverModel) Estimate(elapsed time.Duration) (int64, error) {
	if elapsed < 0 {
		return 0, fmt.Errorf("negative holdover elapsed time: %s", elapsed)
	}
	seconds := elapsed.Seconds()
	return roundHoldoverOffset(oscillatorHoldoverT0 + seconds*(model.slope+model.halfAging*seconds))
}

func roundHoldoverOffset(estimate float64) (int64, error) {
	offset := math.Round(estimate)
	if math.IsNaN(offset) || math.IsInf(offset, 0) || offset >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("holdover estimate is not representable in nanoseconds")
	}
	return int64(offset), nil
}
